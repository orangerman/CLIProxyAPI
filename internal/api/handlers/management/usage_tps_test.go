package management

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagehistory"
)

func TestGetUsageTPSResponses(t *testing.T) {
	usagehistory.Configure(t.TempDir())
	for _, tc := range []struct {
		query string
		code  int
		field string
	}{
		{"", http.StatusOK, "live"},
		{"?time_zone=Asia%2FShanghai", http.StatusOK, "days"},
		{"?time_zone=Invalid%2FZone", http.StatusBadRequest, "error"},
	} {
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/observability/usage/tps"+tc.query, nil)
		(&Handler{}).GetUsageTPS(ctx)
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if rec.Code != tc.code || payload[tc.field] == nil || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s status=%d body=%s", tc.query, rec.Code, rec.Body.String())
		}
	}
}
