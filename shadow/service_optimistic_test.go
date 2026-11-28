package shadow

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"ruff.io/tio/db/mock"
	"ruff.io/tio/pkg/model"
)

type conflictOnceRepo struct {
	Repo
	updates int
	failed  bool
}

func (r *conflictOnceRepo) Update(ctx context.Context, thingId string, version int64, s Shadow) (*Shadow, error) {
	r.updates++
	if !r.failed {
		r.failed = true
		return nil, model.ErrVersionConflict
	}
	return r.Repo.Update(ctx, thingId, version, s)
}

func TestSetDesiredRetriesVersionConflict(t *testing.T) {
	ctx := context.Background()
	db := mock.NewSqliteConnTest()
	require.NoError(t, db.AutoMigrate(&Entity{}, &ConnStatusEntity{}))
	base := NewShadowRepo(db)
	_, err := base.Create(ctx, "retry-thing", DefaultShadow("retry-thing"))
	require.NoError(t, err)

	repo := &conflictOnceRepo{Repo: base}
	svc := NewSvc(repo, presenceSnapshot{}, Config{})
	_, err = svc.SetDesired(ctx, "retry-thing", StateReq{
		State: StateDR{Desired: StateValue{"color": "red"}},
	})
	require.NoError(t, err)
	require.Equal(t, 2, repo.updates, "must retry once after a version conflict")

	got, err := base.Get(ctx, "retry-thing")
	require.NoError(t, err)
	require.Equal(t, "red", got.State.Desired["color"])
}
