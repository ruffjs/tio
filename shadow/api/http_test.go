package api_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	restful "github.com/emicklei/go-restful/v3"
	"github.com/stretchr/testify/require"
	"ruff.io/tio/db/mock"
	"ruff.io/tio/shadow"
	shadowapi "ruff.io/tio/shadow/api"
	shadowmock "ruff.io/tio/shadow/mock"
	"ruff.io/tio/shadow/wire"
	"ruff.io/tio/thing"
)

func newShadowServer(t *testing.T) (*httptest.Server, shadow.Service) {
	db := mock.NewSqliteConnTest()
	require.NoError(t, db.AutoMigrate(&shadow.Entity{}, &shadow.ConnStatusEntity{}))
	svc := wire.InitSvc(db, shadowmock.NewConnectivity(), shadow.Config{})

	ctx := context.Background()
	ws := new(restful.WebService)
	ws.Path("/api/v1").Consumes(restful.MIME_JSON).Produces(restful.MIME_JSON)
	ws.Route(ws.PATCH("/things/{id}/shadow/desired").To(shadowapi.PatchDesiredStateHandler(ctx, svc)))
	ws.Route(ws.PUT("/things/{id}/shadow/tags").To(shadowapi.SetTagsHandler(ctx, svc)))

	c := restful.NewContainer()
	c.Add(ws)
	return httptest.NewServer(c), svc
}

func doJSON(t *testing.T, svr *httptest.Server, method, path string, body any) int {
	b, err := json.Marshal(body, json.Deterministic(true))
	require.NoError(t, err)
	req, err := http.NewRequest(method, svr.URL+path, bytes.NewReader(b))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := svr.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	buf := new(bytes.Buffer)
	_, _ = buf.ReadFrom(resp.Body)
	t.Logf("%s %s -> %d %s", method, path, resp.StatusCode, buf.String())
	return resp.StatusCode
}

func TestMethodRejectsNegativeResponseTimeout(t *testing.T) {
	ws := new(restful.WebService).Path("/things")
	ws.Route(ws.POST("/{id}/methods/{name}").To(shadowapi.InvokeMethodHandler(t.Context(), nil, nil)))
	c := restful.NewContainer()
	c.Add(ws)
	req := httptest.NewRequest(http.MethodPost, "/things/device/methods/echo", bytes.NewBufferString(`{"respTimeout":-1}`))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()

	c.ServeHTTP(resp, req)

	require.Equal(t, http.StatusBadRequest, resp.Code)
	require.Contains(t, resp.Body.String(), "respTimeout")
}

func TestShadowAPIVersionConflictReturns409(t *testing.T) {
	svr, svc := newShadowServer(t)
	defer svr.Close()

	thingId := fmt.Sprintf("api-409-%d", time.Now().UnixNano())
	_, err := svc.Create(context.Background(), thingId)
	require.NoError(t, err)

	desired := map[string]any{
		"clientToken": "token-1",
		"version":     1,
		"state":       map[string]any{"desired": map[string]any{"a": 1}},
	}
	require.Equal(t, http.StatusOK, doJSON(t, svr, http.MethodPatch, "/api/v1/things/"+thingId+"/shadow/desired", desired))
	require.Equal(t, http.StatusConflict, doJSON(t, svr, http.MethodPatch, "/api/v1/things/"+thingId+"/shadow/desired", desired))

	tagsWithVersion := map[string]any{"version": 1, "tags": map[string]any{"zone": "x"}}
	require.Equal(t, http.StatusOK, doJSON(t, svr, http.MethodPut, "/api/v1/things/"+thingId+"/shadow/tags", tagsWithVersion))

	tagsWithoutVersion := map[string]any{"tags": map[string]any{"zone": "y"}}
	require.Equal(t, http.StatusOK, doJSON(t, svr, http.MethodPut, "/api/v1/things/"+thingId+"/shadow/tags", tagsWithoutVersion))

	// Version must still be 2 after SetTag calls.
	desiredV2 := map[string]any{
		"clientToken": "token-2",
		"version":     2,
		"state":       map[string]any{"desired": map[string]any{"a": 2}},
	}
	require.Equal(t, http.StatusOK, doJSON(t, svr, http.MethodPatch, "/api/v1/things/"+thingId+"/shadow/desired", desiredV2))
}

type methodThings struct{ thing.Service }

func (methodThings) Exist(context.Context, string) (bool, error) { return true, nil }

type loggedMethod struct{ shadow.MethodHandler }

func (loggedMethod) InvokeMethod(_ context.Context, req shadow.MethodReqMsg) (shadow.MethodResp, error) {
	switch req.Method {
	case "slow":
		time.Sleep(2100 * time.Millisecond)
	case "zero":
		return shadow.MethodResp{Code: 0}, nil
	case "created":
		return shadow.MethodResp{Code: 201}, nil
	case "expired":
		return shadow.MethodResp{Code: 410}, nil
	case "canceled":
		return shadow.MethodResp{}, context.Canceled
	case "deadline":
		return shadow.MethodResp{}, fmt.Errorf("waiting: %w", context.DeadlineExceeded)
	case "fail":
		return shadow.MethodResp{}, fmt.Errorf("publish failed")
	}
	return shadow.MethodResp{Code: 200, Data: "private-response"}, nil
}

func TestDirectMethodLogsOnce(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	defer slog.SetDefault(old)
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))

	ws := new(restful.WebService).Path("/things")
	ws.Route(ws.POST("/{id}/methods/{name}").To(shadowapi.InvokeMethodHandler(t.Context(), loggedMethod{}, methodThings{})))
	c := restful.NewContainer()
	c.Add(ws)
	for _, tc := range []struct {
		method, level string
		status        int
	}{
		{"fast", "DEBUG", 200},
		{"slow", "WARN", 200},
		{"zero", "DEBUG", 200},
		{"created", "WARN", 200},
		{"expired", "WARN", 200},
		{"canceled", "WARN", 500},
		{"deadline", "WARN", 500},
		{"fail", "ERROR", 500},
	} {
		synctest.Test(t, func(t *testing.T) {
			logs.Reset()
			req := httptest.NewRequest(http.MethodPost, "/things/device/methods/"+tc.method, bytes.NewBufferString(`{"data":"private-request"}`))
			req.Header.Set("Content-Type", "application/json")
			resp := httptest.NewRecorder()
			c.ServeHTTP(resp, req)
			require.Equal(t, tc.status, resp.Code)
			require.Equal(t, 1, bytes.Count(logs.Bytes(), []byte("\n")))
			require.Contains(t, logs.String(), "level="+tc.level)
			require.Contains(t, logs.String(), "client_token=tk-sys-")
			require.Contains(t, logs.String(), "exists_ms=")
			require.NotContains(t, logs.String(), "private-")
			if tc.method == "expired" {
				require.Contains(t, logs.String(), "code=410")
				require.Contains(t, resp.Body.String(), `"code":410`)
			}
			if tc.method == "slow" {
				require.Contains(t, logs.String(), "total_ms=2100")
			}
		})
	}
}
