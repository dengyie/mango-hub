package client

import (
	"testing"
	"time"

	"github.com/dengyie/mangohub/hub/cmd/flags"
	"github.com/dengyie/mangohub/hub/database/clients"
	"github.com/dengyie/mangohub/hub/database/dbcore"
	"github.com/dengyie/mangohub/hub/database/models"
	"github.com/dengyie/mangohub/hub/database/trafficguard"
	v2 "github.com/dengyie/mangohub/protocol/v2"
)

func TestHandleV2RPCNetGuardResult(t *testing.T) {
	flags.DatabaseType = "sqlite"
	flags.DatabaseFile = "file:v2_netguard_result?mode=memory&cache=shared"
	uuid := "v2-netguard-result-node"
	db := dbcore.GetDBInstance()
	db.Where("client = ?", uuid).Delete(&models.TrafficGuardEvent{})
	db.Where("client = ?", uuid).Delete(&models.TrafficGuardPolicy{})
	db.Where("uuid = ?", uuid).Delete(&models.Client{})
	clients.InvalidateClientCache()

	now := time.Now().UTC()
	if err := db.Create(&models.Client{
		UUID:              uuid,
		Token:             "v2-ng-token",
		Name:              "NetGuardResultNode",
		NetGuardAvailable: true,
		NetGuardBackend:   "nft",
		CreatedAt:         now,
		UpdatedAt:         now,
	}).Error; err != nil {
		t.Fatalf("create client: %v", err)
	}
	clients.InvalidateClientCache()
	t.Cleanup(func() {
		db.Where("client = ?", uuid).Delete(&models.TrafficGuardEvent{})
		db.Where("client = ?", uuid).Delete(&models.TrafficGuardPolicy{})
		db.Where("uuid = ?", uuid).Delete(&models.Client{})
		clients.InvalidateClientCache()
	})

	resp := handleV2RPC(uuid, v2.Request{
		JSONRPC: v2.Version,
		ID:      "ng-res-1",
		Method:  v2.MethodAgentNetGuardResult,
		Params: v2.NetGuardResultParams{
			RequestID: "req-1",
			Action:    "isolate",
			Success:   true,
			State: v2.NetGuardReport{
				Available:   true,
				Backend:     "nft",
				Isolated:    true,
				Mode:        "quarantine",
				Reason:      "1h > 20GiB",
				TriggeredBy: "hub_auto",
				IsolatedAt:  &now,
			},
			Timestamp: now,
		},
	}, false)
	if resp.Error != nil {
		t.Fatalf("expected success response for %s, got %+v", v2.MethodAgentNetGuardResult, resp.Error)
	}

	p, err := trafficguard.GetPolicy(uuid)
	if err != nil || p == nil || !p.Isolated || p.IsolatedMode != "quarantine" {
		t.Fatalf("expected persisted isolated policy, got p=%+v err=%v", p, err)
	}
	evs, err := trafficguard.ListEvents(uuid, "", 10)
	if err != nil || len(evs) == 0 || evs[0].EventType != "isolate_succeeded" {
		t.Fatalf("expected isolate_succeeded event, got evs=%+v err=%v", evs, err)
	}
}
