package thing

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sync"
	"time"

	"ruff.io/tio/connector"

	"github.com/pkg/errors"
	"ruff.io/tio"
	"ruff.io/tio/metrics"
	"ruff.io/tio/pkg/cache"
	"ruff.io/tio/pkg/model"
	"ruff.io/tio/shadow"
)

type Service interface {
	Create(ctx context.Context, th Thing, tags shadow.TagsValue, upsert bool) (Thing, error)
	Update(ctx context.Context, id string, tu ThingPatch) error
	Delete(ctx context.Context, id string) error
	Query(ctx context.Context, pq PageQuery) (Page, error)
	Get(ctx context.Context, id string) (*Thing, error)
	Exist(ctx context.Context, id string) (bool, error)
	UpdateAuthValue(ctx context.Context, id string, authValue string) error

	// Binding a thing to a gateway thing means that the gateway has full authority
	// to communicate with the tio on behalf of the device
	// One thing can only be bound to one gateway
	// One gateway can bind multiple things
	BindToGateway(ctx context.Context, thingIds []string, gatewayThingId string) error
	UnbindFromGateway(ctx context.Context, thingIds []string, gatewayThingId string) error
	IsBoundGateway(ctx context.Context, thingId, gatewayThingId string) (bool, error)
	GetBoundThingIds(ctx context.Context, gatewayThingId string) ([]string, error)
}

type Page = model.PageData[ThingWithConnStatus]

type PageQuery struct {
	Enabled        *bool   `json:"enabled"`
	IsGateway      *bool   `json:"isGateway"`
	GatewayThingId *string `json:"gatewayThingId"`
	WithAuthValue  bool    `json:"withAuthValue"`
	WithStatus     bool    `json:"withStatus"`
	model.PageQuery
}

const (
	thingCacheTTL       = 30 * time.Second
	boundThingsCacheTTL = 30 * time.Second
	gatewayBindCacheTTL = 5 * time.Minute
)

type thingSvc struct {
	repo             Repo
	idProvider       tio.IdProvider
	shadowSvc        shadow.Service
	connector        connector.Connectivity
	thingCache       *cache.Cache
	boundThingsCache *cache.Cache
	gatewayBindCache *cache.Cache

	cacheInvalidatorMu sync.RWMutex
	cacheInvalidator   func(thingId, gatewayThingId string)
}

// SetCacheInvalidator registers a callback invoked after local thing/binding
// mutations so peer cluster nodes can drop stale caches.
func (t *thingSvc) SetCacheInvalidator(fn func(thingId, gatewayThingId string)) {
	t.cacheInvalidatorMu.Lock()
	t.cacheInvalidator = fn
	t.cacheInvalidatorMu.Unlock()
}

// InvalidateLocalCache removes thing and/or gateway binding entries from local
// caches without re-broadcasting to peers.
func (t *thingSvc) InvalidateLocalCache(thingId, gatewayThingId string) {
	if thingId != "" {
		invalidateDeviceProfile(thingId)
		t.invalidateThingCache(thingId)
		t.delBoundCache(thingId)
		if ss, ok := t.shadowSvc.(interface{ InvalidateLocalCache(string) }); ok {
			ss.InvalidateLocalCache(thingId)
		}
	}
	if gatewayThingId == "*" {
		t.flushGatewayBoundCache()
	} else if gatewayThingId != "" {
		t.invalidateGatewayBoundCache(gatewayThingId)
	}
}

func (t *thingSvc) notifyCacheInvalidated(thingId, gatewayThingId string) {
	t.cacheInvalidatorMu.RLock()
	fn := t.cacheInvalidator
	t.cacheInvalidatorMu.RUnlock()
	if fn != nil {
		fn(thingId, gatewayThingId)
	}
}

var _ Service = (*thingSvc)(nil)

func NewSvc(repo Repo, idProvider tio.IdProvider, ss shadow.Service, connector connector.Connectivity) Service {
	return &thingSvc{
		repo:             repo,
		idProvider:       idProvider,
		shadowSvc:        ss,
		connector:        connector,
		thingCache:       cache.New(thingCacheTTL, time.Minute),
		boundThingsCache: cache.New(boundThingsCacheTTL, time.Minute),
		gatewayBindCache: cache.New(gatewayBindCacheTTL, time.Minute),
	}
}

func (t *thingSvc) Create(ctx context.Context, th Thing, tags shadow.TagsValue, upsert bool) (Thing, error) {
	if err := model.ValidateDeviceProfile(th.MessageProtocol, th.PayloadEncoding); err != nil {
		return Thing{}, err
	}
	var old *Thing
	exist := false
	if th.Id == "" {
		id, err := t.idProvider.ID()
		if err != nil {
			return Thing{}, errors.Wrap(err, "id generate")
		}
		th.Id = id
	} else {
		if !IdValid(th.Id) {
			return Thing{}, errors.WithMessagef(model.ErrInvalidParams, "id %q", th.Id)
		}

		var err error
		old, err = t.repo.Get(ctx, th.Id)
		if err != nil {
			return Thing{}, errors.Wrap(err, "get thing "+th.Id)
		}
		if old != nil {
			exist = true
			if !upsert {
				return Thing{}, model.ErrDuplicated
			}
		}
	}
	if th.AuthType == "" {
		th.AuthType = AuthTypePassword
	}

	var res Thing
	var err error
	// TODO optimize: in one transaction
	if upsert && exist {
		patch := thingPatch{
			AuthType:       &th.AuthType,
			AuthValue:      &th.AuthValue,
			Enabled:        &th.Enabled,
			GatewayThingId: &th.GatewayThingId,
		}
		// upsert omits or clears profile fields to keep the stored value
		if th.MessageProtocol != "" {
			patch.MessageProtocol = &th.MessageProtocol
		}
		if th.PayloadEncoding != "" {
			patch.PayloadEncoding = &th.PayloadEncoding
		}
		err = t.repo.Update(ctx, th.Id, patch)
		if err != nil {
			return Thing{}, err
		}
		invalidateDeviceProfile(th.Id)
		t.invalidateThingCache(th.Id)
		var invGw string
		if old != nil && old.GatewayThingId != "" {
			t.delBoundCache(th.Id)
			t.invalidateGatewayBoundCache(old.GatewayThingId)
			invGw = old.GatewayThingId
		}
		if th.GatewayThingId != "" {
			t.delBoundCache(th.Id)
			t.invalidateGatewayBoundCache(th.GatewayThingId)
			if invGw != "" && invGw != th.GatewayThingId {
				invGw = "*"
			} else {
				invGw = th.GatewayThingId
			}
		}
		if ss, ok := t.shadowSvc.(interface{ InvalidateLocalCache(string) }); ok {
			ss.InvalidateLocalCache(th.Id)
		}
		t.notifyCacheInvalidated(th.Id, invGw)
		if tags != nil {
			if err := t.shadowSvc.SetTag(ctx, th.Id, shadow.TagsReq{Tags: tags}); err != nil {
				return Thing{}, err
			}
		}
		n, err := t.repo.Get(ctx, th.Id)
		if err != nil {
			return Thing{}, err
		}
		if n != nil {
			t.delBoundCache(th.Id)
			t.invalidateGatewayBoundCache(n.GatewayThingId)
		}
		res = *n
	} else {
		res, err = t.repo.Create(ctx, th, tags)
		if err != nil {
			return Thing{}, err
		}
		t.invalidateThingCache(res.Id)
		if res.GatewayThingId != "" {
			t.delBoundCache(res.Id)
			t.invalidateGatewayBoundCache(res.GatewayThingId)
		}
		// notify shadow service
		t.shadowSvc.NotifyCreated(th.Id, shadow.ShadowWithEnable{Shadow: shadow.DefaultShadow(th.Id), Enabled: true})
	}

	return res, nil
}

func (t *thingSvc) Update(ctx context.Context, id string, tu ThingPatch) error {
	if ok, err := t.repo.Exist(ctx, id); err != nil {
		return err
	} else if !ok {
		return errors.WithMessagef(model.ErrNotFound, "thing %q", id)
	}
	if tu.MessageProtocol != nil || tu.PayloadEncoding != nil {
		var mp, pe string
		if tu.MessageProtocol != nil {
			mp = *tu.MessageProtocol
		}
		if tu.PayloadEncoding != nil {
			pe = *tu.PayloadEncoding
		}
		if err := model.ValidateDeviceProfile(mp, pe); err != nil {
			return err
		}
	}
	patch := thingPatch{
		Enabled:         tu.Enabled,
		MessageProtocol: tu.MessageProtocol,
		PayloadEncoding: tu.PayloadEncoding,
	}

	if err := t.repo.Update(ctx, id, patch); err != nil {
		return err
	} else if tu.Enabled != nil && !*tu.Enabled {
		t.connector.Close(id)
	}
	invalidateDeviceProfile(id)
	t.invalidateThingCache(id)
	if tu.Enabled != nil {
		if ss, ok := t.shadowSvc.(interface{ InvalidateLocalCache(string) }); ok {
			ss.InvalidateLocalCache(id)
		}
	}
	t.notifyCacheInvalidated(id, "")
	return nil
}

func (t *thingSvc) Delete(ctx context.Context, id string) error {
	err := t.repo.Delete(ctx, id)
	if err != nil {
		return err
	}
	invalidateDeviceProfile(id)
	t.invalidateThingCache(id)
	t.delBoundCache(id)
	t.flushGatewayBoundCache()
	t.notifyCacheInvalidated(id, "*")
	removeErr := t.connector.Remove(id)
	if removeErr != nil {
		slog.Error("Failed to close thing connector client", "id", id, "error", removeErr)
	}
	// notify shadow service
	t.shadowSvc.NotifyDeleted(id)
	return removeErr
}

func (t *thingSvc) Query(ctx context.Context, pq PageQuery) (Page, error) {
	p, err := t.repo.Query(ctx, pq)
	if err != nil {
		return Page{}, err
	}
	return p, nil
}

func (t *thingSvc) Get(ctx context.Context, id string) (*Thing, error) {
	if t.thingCache != nil {
		if v, ok := t.thingCache.Get(id); ok {
			cp := v.(Thing)
			return &cp, nil
		}
	}
	ch, err := t.repo.Get(ctx, id)
	if err != nil {
		metrics.DBErrors.WithLabelValues("thing", "get").Inc()
		return ch, err
	}
	if ch == nil {
		err = errors.Wrap(model.ErrNotFound, fmt.Sprintf("thingId %s", id))
		return nil, err
	}
	if t.thingCache != nil {
		t.thingCache.Set(id, *ch, cache.DefaultExpiration)
	}
	return ch, nil
}

func (t *thingSvc) Exist(ctx context.Context, id string) (bool, error) {
	e, err := t.repo.Exist(ctx, id)
	if err != nil {
		return false, errors.Wrapf(err, "check thing %q exist from db", id)
	}
	return e, err
}

func (t *thingSvc) BindToGateway(ctx context.Context, thingIds []string, gatewayThingId string) error {
	if len(thingIds) == 0 {
		return fmt.Errorf("thingId cannot be empty")
	}
	if slices.Contains(thingIds, gatewayThingId) {
		return fmt.Errorf("the binding gatewayThingId cannot be the current thingId")
	}
	if len(thingIds) == 0 || gatewayThingId == "" {
		return fmt.Errorf("thingId or gatewayThingId cannot be empty")
	}

	gw, err := t.repo.Get(ctx, gatewayThingId)
	if err != nil {
		return errors.Errorf("get thing %q", gatewayThingId)
	}
	if gw == nil {
		return errors.WithMessagef(model.ErrNotFound, "thing %q", gatewayThingId)
	}
	if !gw.IsGateway {
		return errors.WithMessage(model.ErrInvalidParams, "only gateway thing can be the target to bind")
	}

	ths, err := t.validBindThings(ctx, thingIds)
	if err != nil {
		return err
	}

	err = t.repo.UpdateBatch(ctx, thingIds, thingPatch{GatewayThingId: &gatewayThingId})
	t.invalidateGatewayBoundCache(gatewayThingId)
	for _, th := range ths {
		t.invalidateGatewayBoundCache(th.GatewayThingId)
	}
	for _, id := range thingIds {
		t.delBoundCache(id)
		t.invalidateThingCache(id)
		t.notifyCacheInvalidated(id, gatewayThingId)
	}
	for _, th := range ths {
		if th.GatewayThingId != "" && th.GatewayThingId != gatewayThingId {
			t.notifyCacheInvalidated("", th.GatewayThingId)
		}
	}
	return err
}

func (t *thingSvc) UnbindFromGateway(ctx context.Context, thingIds []string, gatewayThingId string) error {
	ths, err := t.validBindThings(ctx, thingIds)
	if err != nil {
		return err
	}
	ids := thingIds
	// If gatewayThingId is empty, unbind all things
	if len(thingIds) == 0 {
		l, err := t.repo.Query(ctx, PageQuery{GatewayThingId: &gatewayThingId,
			PageIndex: 1, PageSize: MaxBindThings})
		if err != nil {
			return errors.WithMessage(err, "query gateway bound things")
		}
		if len(l.Content) == 0 {
			return nil
		}
		for _, th := range l.Content {
			ids = append(ids, th.Thing.Id)
		}
	}

	gw := ""
	err = t.repo.UpdateBatch(ctx, ids, thingPatch{GatewayThingId: &gw})
	t.invalidateGatewayBoundCache(gatewayThingId)
	for _, th := range ths {
		t.invalidateGatewayBoundCache(th.GatewayThingId)
	}
	for _, id := range ids {
		t.delBoundCache(id)
		t.invalidateThingCache(id)
		t.notifyCacheInvalidated(id, gatewayThingId)
	}
	return err
}

func (t *thingSvc) validBindThings(ctx context.Context, thingIds []string) ([]Thing, error) {
	if len(thingIds) > MaxBindThings {
		return nil, fmt.Errorf("things count cannot exceed %d", MaxBindThings)
	}
	ths, err := t.repo.GetBatch(ctx, thingIds)
	if err != nil {
		return nil, fmt.Errorf("get things %q", thingIds)
	}
	for _, th := range ths {
		if th.IsGateway {
			return nil, fmt.Errorf("gateway thing cannot unbind from or bind to another gateway")
		}
	}
	if len(ths) != len(thingIds) {
		var notfound []string
		for _, id := range thingIds {
			found := false
			for _, th := range ths {
				if id == th.Id {
					found = true
					break
				}
			}
			if !found {
				notfound = append(notfound, id)
			}
		}
		return nil, errors.WithMessagef(model.ErrNotFound, "things %q", notfound)
	}

	return ths, nil
}

func (t *thingSvc) IsBoundGateway(ctx context.Context, thingId, gatewayThingId string) (bool, error) {
	if t.gatewayBindCache != nil {
		if gw, ok := t.gatewayBindCache.Get(thingId); ok {
			if gw == gatewayThingId {
				return true, nil
			}
			return false, nil
		}
	}

	th, err := t.Get(ctx, thingId)
	boundGw := ""
	if err != nil {
		if !errors.Is(err, model.ErrNotFound) {
			return false, errors.WithMessagef(err, "get thing %s", thingId)
		}
	} else if th != nil {
		boundGw = th.GatewayThingId
	}
	res := false

	bound := boundGw == gatewayThingId

	if bound {
		boundGw = gatewayThingId
		res = true
	} else {
		res = false
	}
	if t.gatewayBindCache != nil {
		t.gatewayBindCache.Set(thingId, boundGw, cache.DefaultExpiration)
	}

	return res, nil
}

func (t *thingSvc) invalidateThingCache(id string) {
	if t.thingCache != nil && id != "" {
		t.thingCache.Delete(id)
	}
}

func (t *thingSvc) invalidateGatewayBoundCache(gatewayThingId string) {
	if t.boundThingsCache != nil && gatewayThingId != "" {
		t.boundThingsCache.Delete(gatewayThingId)
	}
}

func (t *thingSvc) flushGatewayBoundCache() {
	if t.boundThingsCache != nil {
		t.boundThingsCache.Flush()
	}
}

func (t *thingSvc) delBoundCache(thingId string) {
	if t.gatewayBindCache != nil {
		t.gatewayBindCache.Delete(thingId)
	}
}

func (t *thingSvc) GetBoundThingIds(ctx context.Context, gatewayThingId string) ([]string, error) {
	if t.boundThingsCache != nil {
		if v, ok := t.boundThingsCache.Get(gatewayThingId); ok {
			ids := v.([]string)
			return append([]string(nil), ids...), nil
		}
	}
	l, err := t.repo.Query(ctx, PageQuery{
		GatewayThingId: &gatewayThingId,
		PageIndex:      1, PageSize: MaxBindThings,
	})
	if err != nil {
		metrics.DBErrors.WithLabelValues("thing", "get_bound_things").Inc()
		return nil, errors.WithMessage(err, "query gateway bound things")
	}
	ids := make([]string, 0, len(l.Content))
	for _, th := range l.Content {
		ids = append(ids, th.Thing.Id)
	}
	if t.boundThingsCache != nil {
		t.boundThingsCache.Set(gatewayThingId, append([]string(nil), ids...), cache.DefaultExpiration)
	}
	return ids, nil
}

func (t *thingSvc) UpdateAuthValue(ctx context.Context, id string, authValue string) error {
	if ok, err := t.repo.Exist(ctx, id); err != nil {
		return err
	} else if !ok {
		return errors.WithMessagef(model.ErrNotFound, "thing %q", id)
	}

	patch := thingPatch{AuthValue: &authValue}
	if err := t.repo.Update(ctx, id, patch); err != nil {
		return err
	}
	t.invalidateThingCache(id)
	t.notifyCacheInvalidated(id, "")
	return nil
}

var idRegexp = regexp.MustCompile("^[0-9a-zA-Z_-]+$")

func IdValid(id string) bool {
	return idRegexp.MatchString(id)
}
