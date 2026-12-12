package jsonrpc

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/dengyie/mangohub/hub/database/clients"
	"github.com/dengyie/mangohub/hub/database/dbcore"
	"github.com/dengyie/mangohub/hub/database/models"
	"github.com/dengyie/mangohub/hub/database/trafficguard"
	"github.com/dengyie/mangohub/hub/pkg/rpc"
	agent_runtime "github.com/dengyie/mangohub/hub/web/agent"
	v2 "github.com/dengyie/mangohub/protocol/v2"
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

	// Verify events list works after recording an event.
	_ = trafficguard.RecordEvent(&models.TrafficGuardEvent{
		Client: uuid, ClientName: "Tokyo-Test", EventType: "anomaly_warn", Severity: "critical", Rule: "1h", Message: "burst",
	})
	evsRes, jerr := adminListTrafficGuardEvents(adminCtx, rpc.NewRequest(6, "admin:listTrafficGuardEvents", map[string]any{"uuid": uuid}))
	if jerr != nil {
		t.Fatalf("adminListTrafficGuardEvents: %+v", jerr)
	}
	evsJSON, _ := json.Marshal(evsRes)
	var evs []models.TrafficGuardEvent
	_ = json.Unmarshal(evsJSON, &evs)
	if len(evs) == 0 || evs[0].Client != uuid {
		t.Fatalf("expected events for %s, got %+v", uuid, evs)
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
