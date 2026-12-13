package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	common "github.com/TicketsBot-cloud/common/model"
	"github.com/TicketsBot-cloud/database"
	"github.com/TicketsBot/patreon-db-sync/internal/config"
	"github.com/TicketsBot/patreon-db-sync/internal/patreonproxy"
	"github.com/TicketsBot/patreon-db-sync/internal/utils"
	"github.com/TicketsBot/patreon-db-sync/pkg/model"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v4"
	"go.uber.org/zap"
)

type Daemon struct {
	config  config.Config
	db      *database.Database
	logger  *zap.Logger
	patreon *patreonproxy.Client
}

func NewDaemon(config config.Config, db *database.Database, logger *zap.Logger, patreon *patreonproxy.Client) *Daemon {
	return &Daemon{
		config:  config,
		db:      db,
		logger:  logger,
		patreon: patreon,
	}
}

func (d *Daemon) Start() error {
	d.logger.Info("Starting daemon", zap.Duration("frequency", d.config.RunFrequency))
	ctx := context.Background()

	timer := time.NewTimer(d.config.RunFrequency)
	defer timer.Stop()

	for {
		select {
		case <-timer.C:
			start := time.Now()
			if err := d.doRun(ctx, d.config.ExecutionTimeout); err != nil {
				d.logger.Error("Failed to run", zap.Error(err))
			}

			d.logger.Info("Run completed", zap.Duration("duration", time.Since(start)))

			timer.Reset(d.config.RunFrequency)
		case <-ctx.Done():
			d.logger.Info("Shutting down daemon")
			return nil
		}
	}
}

func (d *Daemon) doRun(ctx context.Context, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	return d.RunOnce(ctx)
}

func (d *Daemon) RunOnce(ctx context.Context) error {
	d.logger.Debug("Running synchronisation")

	start := time.Now()
	defer func() {
		duration := time.Since(start)
		if duration > (d.config.ExecutionTimeout / 2.0) {
			d.logger.Warn("Execution took more than 50% of the timeout", zap.Duration("duration", duration))
		}
	}()

	d.logger.Debug("Fetching entitlements")
	res, err := d.patreon.ListEntitlements(ctx, false)
	if err != nil {
		return err
	}

	allowRemovals := true
	if len(res.Entitlements) < d.config.MinEntitlementsThreshold {
		d.logger.Warn("Number of entitlements below threshold", zap.Int("count", len(res.Entitlements)))
		allowRemovals = false
	}

	if res.LastPollTime.Before(time.Now().Add(-time.Hour)) {
		d.logger.Warn("Last poll time is older than 1 hour", zap.Time("last_poll_time", res.LastPollTime))
		allowRemovals = false
	}

	if !allowRemovals {
		d.logger.Warn("Continuing, but not removing entitlements")
	}

	tx, err := d.db.BeginTx(ctx)
	if err != nil {
		return err
	}

	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second*15)
		defer cancel()

		// Rollback after a successful Commit returns ErrTxClosed, which is expected
		if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			d.logger.Error("Failed to roll back transaction", zap.Error(err))
		}
	}()

	d.logger.Debug("Fetching all active entitlements")
	allUserSubs, err := d.listAllEntitlementsByUser(ctx)
	if err != nil {
		d.logger.Error("Failed to list all entitlements by user", zap.Error(err))
		return err
	}
	d.logger.Debug("Fetched active entitlements", zap.Int("count", len(allUserSubs)))

	for userId, entitlements := range res.Entitlements {
		if len(entitlements) == 0 {
			d.logger.Warn("User has no entitlements", zap.Uint64("user_id", userId))
			continue
		}

		topEntitlement := d.findTopEntitlement(entitlements)
		if !topEntitlement.ExpiresAt.IsZero() && topEntitlement.ExpiresAt.Add(time.Hour*24*time.Duration(d.config.GracePeriodDays)).Before(time.Now()) {
			d.logger.Debug("Received expired entitlement", zap.Uint64("user_id", userId), zap.Any("entitlement", topEntitlement))
			continue
		}

		d.logger.Debug("Updating entitlement", zap.Uint64("user_id", userId), zap.Any("entitlement", topEntitlement))

		skuId, ok := d.config.TierSkus[topEntitlement.PatreonTierId]
		if !ok {
			d.logger.Error("Failed to find SKU by Patreon tier ID", zap.Any("entitlement", topEntitlement))
			continue
		}

		// Store Patreon entitlement for user
		if err := d.db.LegacyPremiumEntitlements.SetEntitlement(ctx, tx, database.LegacyPremiumEntitlement{
			UserId:    userId,
			TierId:    int32(topEntitlement.Tier),
			SkuLabel:  string(topEntitlement.Label),
			SkuId:     skuId,
			IsLegacy:  topEntitlement.IsLegacy,
			ExpiresAt: topEntitlement.ExpiresAt,
		}); err != nil {
			d.logger.Error("Failed to set entitlement", zap.Uint64("user_id", userId), zap.Error(err))
			return err
		}

		userSubs, ok := allUserSubs[userId]
		if !ok {
			userSubs = make([]common.GuildEntitlementEntry, 0)
		}

		// Filter for source = patreon
		var userSubsPatreon []common.GuildEntitlementEntry
		for _, sub := range userSubs {
			if sub.Source == common.EntitlementSourcePatreon {
				userSubsPatreon = append(userSubsPatreon, sub)
			}
		}

		// A multi-server patron has one Patreon entitlement per selected guild, so treat these as a set.
		if len(userSubsPatreon) > 0 {
			skuChanged := false
			for _, sub := range userSubsPatreon {
				if sub.SkuId != skuId {
					skuChanged = true
					break
				}
			}

			d.logger.Debug("Found existing entitlements", zap.Uint64("user_id", userId), zap.Int("count", len(userSubsPatreon)), zap.Stringer("existing_sku_id", userSubsPatreon[0].SkuId), zap.Stringer("new_sku_id", skuId))

			if skuChanged {
				d.logger.Info("Deleting and recreating entitlement due to differing SKU", zap.Uint64("user_id", userId), zap.Stringer("existing_sku_id", userSubsPatreon[0].SkuId), zap.Stringer("new_sku_id", skuId), zap.Int("count", len(userSubsPatreon)))

				existingGuilds, err := d.db.LegacyPremiumEntitlementGuilds.ListForUser(ctx, tx, userId)
				if err != nil {
					d.logger.Error("Failed to list existing guilds", zap.Uint64("user_id", userId), zap.Error(err))
					return err
				}

				// Mapping rows go first, as they hold a foreign key to entitlements. A mapping can point at an
				// entitlement already past its grace period, which is absent from userSubsPatreon, so collect both.
				staleIds := make(map[uuid.UUID]struct{}, len(userSubsPatreon)+len(existingGuilds))
				for _, existingGuild := range existingGuilds {
					if err := d.db.LegacyPremiumEntitlementGuilds.Delete(ctx, tx, userId, existingGuild.GuildId); err != nil {
						d.logger.Error("Failed to remove legacy premium entitlement guild", zap.Uint64("user_id", userId), zap.Uint64("guild_id", existingGuild.GuildId), zap.Error(err))
						return err
					}
					staleIds[existingGuild.EntitlementId] = struct{}{}
				}

				for _, sub := range userSubsPatreon {
					staleIds[sub.Id] = struct{}{}
				}

				for id := range staleIds {
					if err := d.db.PatreonEntitlements.Delete(ctx, tx, id); err != nil {
						d.logger.Error("Failed to delete existing entitlement link", zap.Uint64("user_id", userId), zap.Stringer("entitlement_id", id), zap.Error(err))
						return err
					}

					if err := d.db.Entitlements.DeleteById(ctx, tx, id); err != nil {
						d.logger.Error("Failed to remove existing entitlement", zap.Uint64("user_id", userId), zap.Stringer("entitlement_id", id), zap.Error(err))
						return err
					}
				}

				// Legacy entitlements are global and recreated below, so only multi-server tiers carry guilds over
				if !topEntitlement.IsLegacy {
					newSkuMaxServers, hasLimit, err := d.db.MultiServerSkus.GetPermittedServerCount(ctx, tx, skuId)
					if err != nil {
						d.logger.Error("Failed to get permitted server count", zap.Uint64("user_id", userId), zap.Stringer("sku_id", skuId), zap.Error(err))
						return err
					}

					if !hasLimit {
						d.logger.Warn("New SKU has no server limit configured, dropping all guilds", zap.Uint64("user_id", userId), zap.Stringer("sku_id", skuId), zap.Int("guild_count", len(existingGuilds)))
					} else {
						if len(existingGuilds) > newSkuMaxServers {
							existingGuilds = existingGuilds[:newSkuMaxServers]
						}

						for _, existingGuild := range existingGuilds {
							entitlement, err := d.db.Entitlements.Create(ctx, tx, utils.Ptr(existingGuild.GuildId), utils.Ptr(userId), skuId, common.EntitlementSourcePatreon, nil)
							if err != nil {
								d.logger.Error("Failed to create entitlement", zap.Uint64("user_id", userId), zap.Uint64("guild_id", existingGuild.GuildId), zap.Error(err))
								return err
							}

							if err := d.db.LegacyPremiumEntitlementGuilds.Insert(ctx, tx, userId, existingGuild.GuildId, entitlement.Id); err != nil {
								d.logger.Error("Failed to insert legacy premium entitlement guild", zap.Uint64("user_id", userId), zap.Uint64("guild_id", existingGuild.GuildId), zap.Error(err))
								return err
							}
						}
					}
				}
			} else {
				// Grace period sets expires_at on every guild entitlement, so every one must be restored
				for _, sub := range userSubsPatreon {
					if sub.ExpiresAt == nil {
						continue
					}

					d.logger.Info("Restoring entitlement from grace period", zap.Uint64("user_id", userId), zap.Stringer("entitlement_id", sub.Id))
					if err := d.db.Entitlements.SetExpiresAt(ctx, tx, sub.Id, nil); err != nil {
						d.logger.Error("Failed to reset expires_at", zap.Uint64("user_id", userId), zap.Error(err))
						return err
					}
				}
			}
		}

		if topEntitlement.IsLegacy {
			// Create entitlement in main entitlement table
			entitlement, err := d.db.Entitlements.Create(ctx, tx, nil, utils.Ptr(userId), skuId, common.EntitlementSourcePatreon, nil)
			if err != nil {
				d.logger.Error("Failed to create entitlement", zap.Uint64("user_id", userId), zap.Error(err))
				return err
			}

			// Link entitlements
			if err := d.db.PatreonEntitlements.Insert(ctx, tx, entitlement.Id, userId); err != nil {
				d.logger.Error("Failed to link entitlement", zap.Uint64("user_id", userId), zap.Error(err))
				return err
			}
		}
	}

	d.logger.Info("Updated entitlements", zap.Int("count", len(res.Entitlements)))

	if allowRemovals {
		legacyEntitlements, err := d.db.LegacyPremiumEntitlements.ListAll(ctx, tx)
		if err != nil {
			return err
		}

		var removedCount int
		for _, existingEntitlement := range legacyEntitlements {
			var valid bool

			userEntitlements, ok := res.Entitlements[existingEntitlement.UserId]
			if ok {
				for _, entitlement := range userEntitlements {
					// Match entitlement: tier should match, as we've already run the update
					if entitlement.Label == model.SkuLabel(existingEntitlement.SkuLabel) &&
						(entitlement.ExpiresAt.IsZero() || entitlement.ExpiresAt.Add(time.Hour*24*time.Duration(d.config.GracePeriodDays)).After(time.Now())) {
						valid = true
						break
					}
				}
			}

			if !valid {
				// Get linked entitlements to check grace period status
				linkedEntitlements, err := d.db.PatreonEntitlements.ListByUser(ctx, tx, existingEntitlement.UserId)
				if err != nil {
					d.logger.Error("Failed to list linked entitlements", zap.Uint64("user_id", existingEntitlement.UserId), zap.Error(err))
					return err
				}

				// Get guild entitlements
				guildEntitlements, err := d.db.LegacyPremiumEntitlementGuilds.ListForUser(ctx, tx, existingEntitlement.UserId)
				if err != nil {
					d.logger.Error("Failed to list guild entitlements", zap.Uint64("user_id", existingEntitlement.UserId), zap.Error(err))
					return err
				}

				// Determine if we should start grace period, continue grace period, or delete
				var shouldDelete bool
				var shouldStartGracePeriod bool

				if len(linkedEntitlements) > 0 {
					// Check the first entitlement's expires_at (all should have same value)
					firstEntitlement := linkedEntitlements[0]
					if firstEntitlement.ExpiresAt == nil {
						// Start grace period
						shouldStartGracePeriod = true
					} else if firstEntitlement.ExpiresAt.Before(time.Now()) {
						// Grace period expired
						shouldDelete = true
					}
				} else if len(guildEntitlements) > 0 {
					// No linked entitlements, check guild entitlements
					// Get the first guild entitlement to check expires_at
					firstGuildEnt, err := d.db.Entitlements.GetById(ctx, tx, guildEntitlements[0].EntitlementId)
					if err != nil {
						d.logger.Error("Failed to get guild entitlement", zap.Uint64("user_id", existingEntitlement.UserId), zap.Error(err))
						return err
					}

					if firstGuildEnt != nil {
						if firstGuildEnt.ExpiresAt == nil {
							shouldStartGracePeriod = true
						} else if firstGuildEnt.ExpiresAt.Before(time.Now()) {
							shouldDelete = true
						}
					}
				}

				if shouldStartGracePeriod {
					// Start grace period by setting expires_at
					gracePeriodEnd := time.Now().Add(time.Hour * 24 * time.Duration(d.config.GracePeriodDays))
					d.logger.Info("Starting grace period for entitlement", zap.Uint64("user_id", existingEntitlement.UserId), zap.Time("expires_at", gracePeriodEnd))

					// Set expires_at for all linked entitlements
					for _, linkedEntitlement := range linkedEntitlements {
						if err := d.db.Entitlements.SetExpiresAt(ctx, tx, linkedEntitlement.Id, &gracePeriodEnd); err != nil {
							d.logger.Error("Failed to set expires_at for linked entitlement", zap.Uint64("user_id", existingEntitlement.UserId), zap.Error(err))
							return err
						}
					}

					// Set expires_at for all guild entitlements
					for _, guildEntitlement := range guildEntitlements {
						if err := d.db.Entitlements.SetExpiresAt(ctx, tx, guildEntitlement.EntitlementId, &gracePeriodEnd); err != nil {
							d.logger.Error("Failed to set expires_at for guild entitlement", zap.Uint64("user_id", existingEntitlement.UserId), zap.Error(err))
							return err
						}
					}
				} else if shouldDelete {
					// Grace period expired - delete everything
					d.logger.Info("Removing entitlement after grace period", zap.Uint64("user_id", existingEntitlement.UserId))

					// Unlink and delete entitlements
					for _, linkedEntitlement := range linkedEntitlements {
						if err := d.db.PatreonEntitlements.Delete(ctx, tx, linkedEntitlement.Id); err != nil {
							d.logger.Error("Failed to unlink entitlement", zap.Uint64("user_id", existingEntitlement.UserId), zap.Error(err))
							return err
						}

						if err := d.db.Entitlements.DeleteById(ctx, tx, linkedEntitlement.Id); err != nil {
							d.logger.Error("Failed to remove linked entitlement", zap.Uint64("user_id", existingEntitlement.UserId), zap.Error(err))
							return err
						}
					}

					// Remove guild entitlements
					for _, guildEntitlement := range guildEntitlements {
						if err := d.db.LegacyPremiumEntitlementGuilds.DeleteByEntitlement(ctx, tx, guildEntitlement.EntitlementId); err != nil {
							d.logger.Error("Failed to remove guild entitlement", zap.Uint64("user_id", existingEntitlement.UserId), zap.Error(err))
							return err
						}

						if err := d.db.Entitlements.DeleteById(ctx, tx, guildEntitlement.EntitlementId); err != nil {
							d.logger.Error("Failed to remove guild entitlement", zap.Uint64("user_id", existingEntitlement.UserId), zap.Error(err))
							return err
						}
					}

					// Remove from legacy table
					if err := d.db.LegacyPremiumEntitlements.Delete(ctx, tx, existingEntitlement.UserId); err != nil {
						d.logger.Error("Failed to remove entitlement", zap.Uint64("user_id", existingEntitlement.UserId), zap.Error(err))
						return err
					}

					removedCount++
				}
			}
		}

		if removedCount > d.config.MaxRemovalsThreshold {
			d.logger.Error("Too many entitlements flagged for removal", zap.Int("count", removedCount))
			return fmt.Errorf("too many entitlements flagged for removal: %d", removedCount)
		}

		d.logger.Info("Removed entitlements", zap.Int("count", removedCount))
	}

	return tx.Commit(ctx)
}

func (d *Daemon) findTopEntitlement(entitlements []model.Entitlement) model.Entitlement {
	top := entitlements[0]

	for _, entitlement := range entitlements {
		if entitlement.Priority > top.Priority {
			top = entitlement
		}
	}

	return top
}

// Includes entitlements past their grace period that removals have not deleted yet (removals are skipped while
// the proxy data looks unhealthy). Leaving them out lets a stale row survive a SKU change and collide on
// patreon_entitlements UNIQUE(user_id), or stay expired after the patron renews on the same SKU.
const allEntitlementsWindow = time.Hour * 24 * 365 * 100

func (d *Daemon) listAllEntitlementsByUser(ctx context.Context) (map[uint64][]common.GuildEntitlementEntry, error) {
	allEntitlements, err := d.db.Entitlements.ListAllUserSubscriptions(ctx, allEntitlementsWindow)
	if err != nil {
		return nil, err
	}

	entitlements := make(map[uint64][]common.GuildEntitlementEntry)
	for _, entitlement := range allEntitlements {
		if entitlement.UserId == nil {
			d.logger.Warn("Found entitlement with nil user ID", zap.Any("entitlement", entitlement))
			continue
		}

		if _, ok := entitlements[*entitlement.UserId]; !ok {
			entitlements[*entitlement.UserId] = make([]common.GuildEntitlementEntry, 0)
		}

		entitlements[*entitlement.UserId] = append(entitlements[*entitlement.UserId], entitlement)
	}

	return entitlements, nil
}
