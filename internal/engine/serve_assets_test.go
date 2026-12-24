package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/myrgic/cogos/internal/providers/assets"
)

// observeOnce runs one asset-observatory cycle over root with a private
// provider, which writes the projection the routes read when the global
// provider has not observed in this process.
func observeOnce(t *testing.T, root string) {
	t.Helper()
	p := assets.New()
	cfg, err := p.LoadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	live, err := p.FetchLive(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := p.ComputePlan(cfg, live, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.ApplyPlan(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
}

func TestAssetsRoutes(t *testing.T) {
	handler, proc := newBlobsTestServer(t)
	root := proc.cfg.WorkspaceRoot
	bs := NewBlobStore(root)
	if err := bs.Init(); err != nil {
		t.Fatal(err)
	}
	h, err := bs.Store([]byte("an asset"), "model/fbx")
	if err != nil {
		t.Fatal(err)
	}
	observeOnce(t, root)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/assets", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/assets = %d %q", rec.Code, rec.Body.String())
	}
	var list struct {
		Summary assets.Summary `json:"summary"`
		Assets  []assets.Row   `json:"assets"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Summary.Count != 1 || len(list.Assets) != 1 || list.Assets[0].Hash != h ||
		list.Assets[0].Verify != assets.VerifyOK || list.Assets[0].ContentType != "model/fbx" {
		t.Fatalf("list = %+v", list)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/assets?drift=any", nil))
	if !strings.Contains(rec.Body.String(), `"assets":[]`) {
		t.Fatalf("drift=any on a clean store = %q; want no assets", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/assets/sha256:"+h, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), h) {
		t.Fatalf("GET /v1/assets/sha256:<hash> = %d %q", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "an asset") {
		t.Fatal("the asset route returned blob bytes")
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/assets/"+strings.Repeat("0", 64), nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown hash = %d; want 404", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/assets?limit=-1", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("limit=-1 = %d; want 400", rec.Code)
	}
}
