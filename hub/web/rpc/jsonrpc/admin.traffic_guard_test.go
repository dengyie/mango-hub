package jsonrpc

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dengyie/mangohub/hub/database/clients"
	"github.com/dengyie/mangohub/hub/database/dbcore"
	"github.com/dengyie/mangohub/hub/database/models"
	"github.com/dengyie/mangohub/hub/database/trafficguard"
	"github.com/dengyie/mangohub/hub/pkg/rpc"
	agent_runtime "github.com/dengyie/mangohub/hub/web/agent"
	"github.com/dengyie/mangohub/hub/web/api"
	v2 "github.com/dengyie/mangohub/protocol/v2"
	"github.com/gin-gonic/gin"
)

func TestAdminTrafficGuardRPCMethods(t *testing.T) {
	if !rpc.IsSensitive("admin:isolateTrafficGuard") || !rpc.IsSensitive("admin:releaseTrafficGuard") {
		t.Fatal("isolateTrafficGuard and releaseTrafficGuard must be marked sensitive")
	}

	uuid := "tg-rpc-test-node"
	db := dbcore.GetDBInstance()
	db.Where("client = ?", uuid).Delete(&models.TrafficGuardEvent{})
	db.Where("client = ?", uuid).Delete(&models.TrafficGuardPolicy{})
	db.Where("uuid = ?", uuid).Delete(&models.Client{})
	clients.InvalidateClientCache()

	now := time.Now().UTC()
	if err := db.Create(&models.Client{
		UUID:              uuid,
		Token:             "tg-rpc-token",
		Name:              "Tokyo-Test",
		NetGuardAvailable: true,
		NetGuardBackend:   "nft",
		TrafficLimit:      2 << 40,
		TrafficLimitType:  "up",
		CreatedAt:         now,
		UpdatedAt:         now,
	}).Error; err != nil {
		t.Fatalf("create client: %v", err)
	}
	clients.InvalidateClientCache()
	agent_runtime.RecordReport(v2.Report{
		UUID:      uuid,
		UpdatedAt: now,
		Network:   v2.NetworkReport{TotalUp: 100 << 30, TotalDown: 10 << 30},
	})
	t.Cleanup(func() {
		agent_runtime.DeleteLatestReport(uuid)
		db.Where("client = ?", uuid).Delete(&models.TrafficGuardEvent{})
		db.Where("client = ?", uuid).Delete(&models.TrafficGuardPolicy{})
		db.Where("uuid = ?", uuid).Delete(&models.Client{})
		clients.InvalidateClientCache()
	})

	adminCtx := rpc.NewContextWithMeta(context.Background(), &rpc.ContextMeta{
		Principal: rpc.NewUserPrincipal("admin-tg"),
		UserUUID:  "admin-tg",
		RemoteIP:  "127.0.0.1",
	})

	// Reject invalid CIDR, invalid mode, invalid webhook URL.
	if _, jerr := adminUpsertTrafficGuardPolicy(adminCtx, rpc.NewRequest(1, "admin:upsertTrafficGuardPolicy", map[string]any{
		"uuid":        uuid,
		"allow_cidrs": []string{"not-a-cidr"},
	})); jerr == nil {
		t.Fatal("expected invalid CIDR to be rejected")
	}
	if _, jerr := adminUpsertTrafficGuardPolicy(adminCtx, rpc.NewRequest(2, "admin:upsertTrafficGuardPolicy", map[string]any{
		"uuid": uuid,
		"mode": "invalid_mode",
	})); jerr == nil {
		t.Fatal("expected invalid mode to be rejected")
	}
	if _, jerr := adminUpsertTrafficGuardPolicy(adminCtx, rpc.NewRequest(3, "admin:upsertTrafficGuardPolicy", map[string]any{
		"uuid":               uuid,
		"cutoff_webhook_url": "ftp://bad.example.com/hook",
	})); jerr == nil {
		t.Fatal("expected non-http webhook URL to be rejected")
	}

	// Save valid quarantine policy.
	res, jerr := adminUpsertTrafficGuardPolicy(adminCtx, rpc.NewRequest(4, "admin:upsertTrafficGuardPolicy", map[string]any{
		"uuid":               uuid,
		"enabled":            true,
		"mode":               "quarantine",
		"local_failsafe":     true,
		"direction":          "up",
		"window_1h_bytes":    int64(20 << 30),
		"ssh_ports":          []int{22, 2222},
		"allow_cidrs":        []string{"10.144.144.0/24"},
		"allow_endpoints":    []string{"tcp:104.208.65.233:11010"},
		"cutoff_webhook_url": "https://hooks.example.com/tg",
	}))
	if jerr != nil {
		t.Fatalf("adminUpsertTrafficGuardPolicy: %+v", jerr)
	}
	raw, _ := json.Marshal(res)
	var status TrafficGuardNodeStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if !status.HasCustomPolicy || status.Policy.Mode != trafficguard.ModeQuarantine || !status.Policy.LocalFailsafe {
		t.Fatalf("unexpected saved status: %+v", status)
	}

	// Verify listTrafficGuard includes our node.
	listRes, jerr := adminListTrafficGuard(adminCtx, rpc.NewRequest(5, "admin:listTrafficGuard", nil))
	if jerr != nil {
		t.Fatalf("adminListTrafficGuard: %+v", jerr)
	}
	listJSON, _ := json.Marshal(listRes)
	var list []TrafficGuardNodeStatus
	_ = json.Unmarshal(listJSON, &list)
	found := false
	for _, item := range list {
		if item.UUID == uuid {
			found = true
			if item.MonthlyUsed != 100<<30 {
				t.Fatalf("expected MonthlyUsed=100GiB, got %d", item.MonthlyUsed)
			}
		}
	}
	if !found {
		t.Fatalf("node %s missing from listTrafficGuard", uuid)
	}

	// Verify events list works after recording multiple events and test REST router query/path bindings.
	_ = trafficguard.RecordEvent(&models.TrafficGuardEvent{
		Client: uuid, ClientName: "Tokyo-Test", EventType: "anomaly_warn", Severity: "critical", Rule: "1h", Message: "burst-1",
	})
	_ = trafficguard.RecordEvent(&models.TrafficGuardEvent{
		Client: uuid, ClientName: "Tokyo-Test", EventType: "anomaly_warn", Severity: "critical", Rule: "24h", Message: "burst-2",
	})
	evsRes, jerr := adminListTrafficGuardEvents(adminCtx, rpc.NewRequest(6, "admin:listTrafficGuardEvents", map[string]any{"uuid": uuid}))
	if jerr != nil {
		t.Fatalf("adminListTrafficGuardEvents: %+v", jerr)
	}
	evsJSON, _ := json.Marshal(evsRes)
	var evs []models.TrafficGuardEvent
	_ = json.Unmarshal(evsJSON, &evs)
	if len(evs) < 2 || evs[0].Client != uuid {
		t.Fatalf("expected >=2 events for %s, got %+v", uuid, evs)
	}

	// Test REST router binding with string query param ?limit=1 and path param :uuid.
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		api.SetPrincipal(c, rpc.NewUserPrincipal("admin-tg"))
		c.Next()
	})
	tgGroup := r.Group("/api/admin/traffic-guard")
	tgGroup.GET("/events", Bind("admin:listTrafficGuardEvents", WithQuery("uuid", "severity", "limit")))
	tgGroup.POST("/:uuid/policy", Bind("admin:upsertTrafficGuardPolicy", WithPath("uuid")))
	tgGroup.DELETE("/:uuid/policy", Bind("admin:deleteTrafficGuardPolicy", WithPath("uuid")))

	reqEv := httptest.NewRequest(http.MethodGet, "/api/admin/traffic-guard/events?uuid="+uuid+"&severity=critical&limit=1", nil)
	wEv := httptest.NewRecorder()
	r.ServeHTTP(wEv, reqEv)
	if wEv.Code != http.StatusOK {
		t.Fatalf("GET /events status=%d body=%s", wEv.Code, wEv.Body.String())
	}
	var restEvResp struct {
		Status string                     `json:"status"`
		Data   []models.TrafficGuardEvent `json:"data"`
	}
	if err := json.Unmarshal(wEv.Body.Bytes(), &restEvResp); err != nil {
		t.Fatalf("unmarshal REST events: %v", err)
	}
	if len(restEvResp.Data) != 1 || restEvResp.Data[0].Client != uuid {
		t.Fatalf("expected limit=1 query param to return 1 event for %s, got %+v", uuid, restEvResp.Data)
	}

	// Invalid limit query must return 400 BadRequest rather than silently ignoring filters.
	reqBad := httptest.NewRequest(http.MethodGet, "/api/admin/traffic-guard/events?uuid="+uuid+"&limit=notanint", nil)
	wBad := httptest.NewRecorder()
	r.ServeHTTP(wBad, reqBad)
	if wBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid limit, got %d (%s)", wBad.Code, wBad.Body.String())
	}

	// POST /:uuid/policy via REST path param without uuid in body.
	reqUp := httptest.NewRequest(http.MethodPost, "/api/admin/traffic-guard/"+uuid+"/policy", bytes.NewBufferString(`{"mode":"quarantine","window_1h_bytes":10737418240}`))
	reqUp.Header.Set("Content-Type", "application/json")
	wUp := httptest.NewRecorder()
	r.ServeHTTP(wUp, reqUp)
	if wUp.Code != http.StatusOK {
		t.Fatalf("POST /:uuid/policy status=%d body=%s", wUp.Code, wUp.Body.String())
	}

	// Refuse deleting policy while node is isolated.
	if err := trafficguard.UpdatePolicyIsolation(uuid, true, "quarantine", "burst", &now, nil); err != nil {
		t.Fatalf("UpdatePolicyIsolation: %v", err)
	}
	reqDelBlocked := httptest.NewRequest(http.MethodDelete, "/api/admin/traffic-guard/"+uuid+"/policy", nil)
	wDelBlocked := httptest.NewRecorder()
	r.ServeHTTP(wDelBlocked, reqDelBlocked)
	if wDelBlocked.Code != http.StatusBadRequest {
		t.Fatalf("expected DELETE policy while isolated to return 400, got %d (%s)", wDelBlocked.Code, wDelBlocked.Body.String())
	}
	if err := trafficguard.UpdatePolicyIsolation(uuid, false, "", "released", nil, nil); err != nil {
		t.Fatalf("clear isolation: %v", err)
	}

	// Delete custom policy reverts node back to global defaults.
	if _, jerr := adminDeleteTrafficGuardPolicy(adminCtx, rpc.NewRequest(7, "admin:deleteTrafficGuardPolicy", map[string]any{"uuid": uuid})); jerr != nil {
		t.Fatalf("adminDeleteTrafficGuardPolicy: %+v", jerr)
	}
	getRes, jerr := adminGetTrafficGuard(adminCtx, rpc.NewRequest(8, "admin:getTrafficGuard", map[string]any{"uuid": uuid}))
	if jerr != nil {
		t.Fatalf("adminGetTrafficGuard: %+v", jerr)
	}
	getJSON, _ := json.Marshal(getRes)
	var afterDel TrafficGuardNodeStatus
	_ = json.Unmarshal(getJSON, &afterDel)
	if afterDel.HasCustomPolicy || afterDel.Policy.Mode != trafficguard.ModeAlertOnly {
		t.Fatalf("expected reverted global default policy, got %+v", afterDel)
	}
}
