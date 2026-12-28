package shadow

import (
	"cmp"
	"context"
	stderrors "errors"
	"log/slog"
	"slices"
	"time"

	"ruff.io/tio/connector"

	"ruff.io/tio/pkg/model"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/pkg/errors"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type shadowRepo struct {
	db *gorm.DB
}

type EntityWithEnable struct {
	Entity
	Enabled bool
}

func (r shadowRepo) ExecWithTx(f func(txtRepo Repo) error) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		txRepo := NewShadowRepo(tx)
		return f(txRepo)
	})
}

func (r shadowRepo) Create(ctx context.Context, thingId string, s Shadow) (*Shadow, error) {
	en, err := toEntity(s)
	if err != nil {
		return nil, err
	}
	err = r.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&en).Error; err != nil {
			return err
		}
		conn := ConnStatusEntity{ThingId: thingId, Connected: false}
		if err := tx.Create(&conn).Error; err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(err, "create shadow")
	}

	ss, err := toShadow(en)
	if err != nil {
		return nil, err
	}
	return &ss, nil
}

func (r shadowRepo) Update(ctx context.Context, thingId string, version int64, s Shadow) (*Shadow, error) {
	en, err := toEntity(s)
	if err != nil {
		return nil, err
	}

	// Always conditional: a write without the version just read would silently
	// overwrite a concurrent update.
	if version <= 0 {
		return nil, errors.Wrap(model.ErrVersionConflict, "update without version")
	}
	// Save() drops the Where clause, so use Updates with an explicit condition.
	res := r.db.Model(&Entity{}).
		Where("thing_id = ? AND version = ?", thingId, version).
		Select("*").
		Updates(&en)
	if res.Error != nil {
		return nil, errors.Wrap(res.Error, "update in db")
	}
	if res.RowsAffected != 1 {
		slog.Error("Update shadow got unexpected affected row", "thingId", thingId, "rowsAffected", res.RowsAffected)
		return nil, errors.Wrap(model.ErrVersionConflict, "")
	}
	// Updates() writes updated_at in the DB but does not assign it to en.
	en.UpdatedAt = time.Now()
	n, err := toShadow(en)
	if err != nil {
		return nil, errors.Wrap(err, "convert entity to shadow")
	}

	return &n, nil
}

func (r shadowRepo) UpdateTags(ctx context.Context, thingId string, tags TagsValue) error {
	t, err := marshalTags(tags)
	if err != nil {
		return err
	}
	res := r.db.WithContext(ctx).Model(&Entity{}).
		Where("thing_id = ?", thingId).
		Update("tags", t)
	if res.Error != nil {
		return errors.Wrap(res.Error, "update tags in db")
	}
	return nil
}

func isTransientMySQLLockError(err error) bool {
	mysqlErr, ok := stderrors.AsType[*mysqldriver.MySQLError](err)
	return ok && (mysqlErr.Number == 1213 || mysqlErr.Number == 1205)
}

// UpdateConnStatus batch update in a transaction with deterministic row lock
// ordering and short retry on transient MySQL deadlock/lock-wait errors.
func (r shadowRepo) UpdateConnStatus(ctx context.Context, s []connector.ClientInfo, restore bool) error {
	if len(s) == 0 {
		return nil
	}
	sorted := slices.Clone(s)
	slices.SortFunc(sorted, func(a, b connector.ClientInfo) int {
		if c := cmp.Compare(a.ClientId, b.ClientId); c != 0 {
			return c
		}
		if c := cmp.Compare(a.PresenceEpoch, b.PresenceEpoch); c != 0 {
			return c
		}
		return cmp.Compare(a.PresenceRevision, b.PresenceRevision)
	})

	backoffs := [...]time.Duration{20 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond}
	var err error
	for attempt := range len(backoffs) + 1 {
		err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			for _, c := range sorted {
				ex := tx.Model(&ConnStatusEntity{ThingId: c.ClientId})
				ts := c.ConnectedAt
				if c.DisconnectedAt != nil && (c.ConnectedAt == nil || c.ConnectedAt.Before(*c.DisconnectedAt)) {
					ts = c.DisconnectedAt
				}
				var up map[string]any
				if c.Connected {
					up = map[string]any{
						"connected":    1,
						"connected_at": c.ConnectedAt,
						"remote_addr":  c.RemoteAddr,
					}
				} else {
					up = map[string]any{
						"connected":       0,
						"disconnected_at": c.DisconnectedAt,
						"remote_addr":     c.RemoteAddr,
					}
					if !restore || c.DisconnectReason != "" {
						up["disconnect_reason"] = c.DisconnectReason
					}
				}
				if c.PresenceRevision != 0 {
					revisionComparison := "presence_revision < ?"
					if restore {
						// Refresh rows present in the startup snapshot before clearing stale rows.
						revisionComparison = "presence_revision <= ?"
					}
					ex = ex.Where("presence_epoch < ? OR (presence_epoch = ? AND "+revisionComparison+")",
						c.PresenceEpoch, c.PresenceEpoch, c.PresenceRevision)
					up["presence_epoch"] = c.PresenceEpoch
					up["presence_revision"] = c.PresenceRevision
				} else {
					ex = ex.Where("presence_revision = 0")
					if ts != nil {
						ex = ex.Where("(connected_at IS NULL OR connected_at <= ?) "+
							"AND (disconnected_at IS NULL OR disconnected_at <= ?)", ts, ts)
					}
				}
				if err := ex.Updates(up).Error; err != nil {
					return err
				}
			}
			return nil
		})
		if err == nil || !isTransientMySQLLockError(err) || attempt == len(backoffs) {
			return err
		}
		timer := time.NewTimer(backoffs[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return err
}

func (r shadowRepo) UpdateAllConnStatusDisconnect(ctx context.Context, updateTimeBefore time.Time) error {
	t := time.Now()
	res := r.db.Model(&ConnStatusEntity{}).
		Where("connected=1 AND updated_at < ?", updateTimeBefore).
		Updates(map[string]any{"connected": 0, "disconnected_at": &t, "disconnect_reason": "system"})
	return res.Error
}

func (r shadowRepo) GetWithStatus(ctx context.Context, thingId string) (*ShadowWithStatus, error) {
	e := EntityWithEnable{}
	res := r.db.WithContext(ctx).Model(&Entity{}).
		Select("t.enabled", "shadow.*").
		Joins("ConnStatus").
		Preload("ConnStatus").
		Joins("LEFT JOIN thing t ON t.id=shadow.thing_id").
		Where("shadow.thing_id=?", thingId).
		First(&e)

	if err := res.Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	se, err := toShadowWithStatus(e)
	if err != nil {
		return nil, err
	}
	return &se, nil
}

func (r shadowRepo) Get(ctx context.Context, thingId string) (*Shadow, error) {
	return r.get(ctx, thingId, false)
}

// GetForUpdate waits for a row lock. On MySQL the driver readTimeout (10s)
// bounds the wait, so a no-version update under long contention fails and the
// client retries instead of holding a transaction open.
func (r shadowRepo) GetForUpdate(ctx context.Context, thingId string) (*Shadow, error) {
	return r.get(ctx, thingId, true)
}

func (r shadowRepo) get(ctx context.Context, thingId string, forUpdate bool) (*Shadow, error) {
	e := Entity{}
	q := r.db.WithContext(ctx).Model(&Entity{})
	if forUpdate {
		q = q.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	res := q.Where("shadow.thing_id=?", thingId).
		First(&e)

	if err := res.Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	se, err := toShadow(e)
	if err != nil {
		return nil, err
	}
	return &se, nil
}

func (r shadowRepo) GetVersion(ctx context.Context, thingId string) (version int64, err error) {
	err = r.db.Select("version").Where("thing_id = ?", thingId).First(&version).Error
	return
}

func (r shadowRepo) Delete(ctx context.Context, thingId string) error {
	err := r.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Delete(&Entity{ThingId: thingId}).Error; err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
		}
		if err := tx.Delete(&ConnStatusEntity{ThingId: thingId}).Error; err != nil {
			return err
		}
		return nil
	})

	return errors.Wrap(err, "delete shadow "+thingId)
}

// Add a temporary struct for query result
type queryResult struct {
	Entity
	Enabled          bool
	Connected        bool
	ConnectedAt      *time.Time
	DisconnectedAt   *time.Time
	DisconnectReason string
	RemoteAddr       string
	ConnUpdatedAt    time.Time
}

func (r shadowRepo) Query(ctx context.Context, pq model.PageQuery, q ParsedQuerySql) (model.PageData[ShadowWithStatus], error) {
	offset := pq.Offset()
	limit := pq.Limit()
	var page model.PageData[ShadowWithStatus]
	var total int64

	db := r.db.WithContext(ctx).
		Model(&Entity{}).
		Select("t.enabled", "shadow.*",
			"ConnStatus.connected AS connected",
			"ConnStatus.connected_at AS connected_at",
			"ConnStatus.disconnected_at AS disconnected_at",
			"ConnStatus.disconnect_reason AS disconnect_reason",
			"ConnStatus.remote_addr AS remote_addr",
			"ConnStatus.updated_at AS conn_updated_at").
		Joins("ConnStatus").
		Joins("INNER JOIN thing t ON t.id=shadow.thing_id")
	if q.Where != "" {
		db.Where(q.Where)
	}

	res := db.Count(&total)
	if res.Error != nil {
		return page, res.Error
	}
	if total == 0 {
		return page, nil
	}
	page.Total = total

	if q.OrderBy != "" {
		db.Order(q.OrderBy)
	}

	// Use temporary struct to receive JOIN results
	queryResults := make([]queryResult, 0)
	res = db.Offset(offset).
		Limit(limit).
		Find(&queryResults)
	if res.Error != nil {
		return page, res.Error
	}

	// Convert to EntityWithEnable
	results := make([]EntityWithEnable, len(queryResults))
	for i, qr := range queryResults {
		results[i] = EntityWithEnable{
			Entity:  qr.Entity,
			Enabled: qr.Enabled,
		}
		results[i].ConnStatus = ConnStatusEntity{
			ThingId:          qr.Entity.ThingId,
			Connected:        qr.Connected,
			ConnectedAt:      qr.ConnectedAt,
			DisconnectedAt:   qr.DisconnectedAt,
			DisconnectReason: qr.DisconnectReason,
			RemoteAddr:       qr.RemoteAddr,
			UpdatedAt:        qr.ConnUpdatedAt,
		}
	}

	l, err := toShadowWithStatusList(results)
	page.Content = l

	return page, err
}

func toShadowWithStatusList(list []EntityWithEnable) ([]ShadowWithStatus, error) {
	res := make([]ShadowWithStatus, len(list))
	for i, v := range list {
		if s, err := toShadowWithStatus(v); err != nil {
			return res, err
		} else {
			res[i] = s
		}
	}
	return res, nil
}

func toShadowWithStatus(v EntityWithEnable) (ShadowWithStatus, error) {
	ss := ShadowWithStatus{}
	if s, err := toShadow(v.Entity); err != nil {
		return ShadowWithStatus{}, errors.WithMessage(err, "entity toShadow")
	} else {
		ss.Shadow = s
	}
	ss.Enabled = v.Enabled
	cs := v.ConnStatus
	ss.Connected = &cs.Connected
	ss.ConnectedAt = cs.ConnectedAt
	ss.DisconnectedAt = cs.DisconnectedAt
	ss.RemoteAddr = cs.RemoteAddr
	return ss, nil
}

var _ Repo = (*shadowRepo)(nil)

func NewShadowRepo(db *gorm.DB) Repo {
	return shadowRepo{db}
}
