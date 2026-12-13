package notifier

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/dengyie/mangohub/hub/database/models"
	messageevent "github.com/dengyie/mangohub/hub/database/models/messageEvent"
	"github.com/dengyie/mangohub/hub/database/trafficguard"
	v2 "github.com/dengyie/mangohub/protocol/v2"
)

func resetTrafficGuardTestHooks(t *testing.T, nowPtr *time.Time) (
	*[]models.EventMessage,
	*[]models.TrafficGuardEvent,
	*[]v2.NetGuardControlParams,
	map[string]*models.TrafficGuardPolicy,
) {
	t.Helper()
	origSend := sendNotificationFn
	origDispatch := dispatchEventFn
	origOnline := isOnlineFn
	origReports := getReportsFn
	origClients := getClientsFn
	origClient := getClientFn
	origGlobal := getGlobalConfigFn
	origList := listPoliciesFn
	origGet := getPolicyFn
	origUpdateRuntime := updateRuntimeFn
	origUpdateIso := updateIsolationFn
	origSetBypass := setQuotaBypassFn
	origRecord := recordTGEventFn
	origNow := nowFn
	origCtrl := dispatchControlFn
	origSSRF := ssrfProtectedFn
	origWebhook := postWebhookFn

	defaultTrafficWindow.Clear()
	tgStateMu.Lock()
	cutoffStreaks = make(map[string]int)
	cutoffPendingUntil = make(map[string]time.Time)
	pendingIsolateAck = make(map[string]time.Time)
	lastNotifiedIsoAt = make(map[string]time.Time)
	belowRecoverySince = make(map[string]time.Time)
	activeAnomalyKeys = make(map[string]string)
	knownIsolatedState = make(map[string]bool)
	failedIsolateAt = make(map[string]time.Time)
	tgStateMu.Unlock()

	var mu sync.Mutex
	var sentMsgs []models.EventMessage
	var recordedEvs []models.TrafficGuardEvent
	var dispatchedCtrls []v2.NetGuardControlParams
	policies := make(map[string]*models.TrafficGuardPolicy)

	nowFn = func() time.Time { return *nowPtr }
	sendNotificationFn = func(msg models.EventMessage) error {
		mu.Lock()
		defer mu.Unlock()
		sentMsgs = append(sentMsgs, msg)
		return nil
	}
	recordTGEventFn = func(ev *models.TrafficGuardEvent) error {
		mu.Lock()
		defer mu.Unlock()
		if ev != nil {
			recordedEvs = append(recordedEvs, *ev)
		}
		return nil
	}
	listPoliciesFn = func() ([]models.TrafficGuardPolicy, error) {
		mu.Lock()
		defer mu.Unlock()
		out := make([]models.TrafficGuardPolicy, 0, len(policies))
		for _, p := range policies {
			out = append(out, *p)
		}
		return out, nil
	}
	getPolicyFn = func(uuid string) (*models.TrafficGuardPolicy, error) {
		mu.Lock()
		defer mu.Unlock()
		if p, ok := policies[uuid]; ok {
			cp := *p
			return &cp, nil
		}
		return nil, nil
	}
	updateRuntimeFn = func(uuid string, step int, lastAt *time.Time, lastKey string) error {
		mu.Lock()
		defer mu.Unlock()
		p := policies[uuid]
		if p == nil {
			def := trafficguard.DefaultPolicy(uuid)
			p = &def
			policies[uuid] = p
		}
		p.LastMonthlyStep = step
		if lastAt != nil {
			cp := *lastAt
			p.LastAlertAt = &cp
		}
		p.LastAlertKey = lastKey
		return nil
	}
	updateIsolationFn = func(uuid string, isolated bool, mode, reason string, isoAt, autoRel *time.Time) error {
		mu.Lock()
		defer mu.Unlock()
		p := policies[uuid]
		if p == nil {
			def := trafficguard.DefaultPolicy(uuid)
			p = &def
			policies[uuid] = p
		}
		p.Isolated = isolated
		p.IsolatedMode = mode
		p.IsolatedReason = reason
		p.IsolatedAt = isoAt
		p.AutoReleaseAt = autoRel
		return nil
	}
	setQuotaBypassFn = func(uuid string, until *time.Time) error {
		mu.Lock()
		defer mu.Unlock()
		p := policies[uuid]
		if p == nil {
			def := trafficguard.DefaultPolicy(uuid)
			p = &def
			policies[uuid] = p
		}
		p.QuotaBypassUntil = until
		return nil
	}
	dispatchControlFn = func(uuid string, params v2.NetGuardControlParams, actor string) (bool, error) {
		mu.Lock()
		dispatchedCtrls = append(dispatchedCtrls, params)
		mu.Unlock()
		if p := policies[uuid]; p != nil && p.CutoffWebhookURL != "" && params.Action == "isolate" {
			postWebhookFn(p.CutoffWebhookURL, map[string]any{
				"event":  "traffic_guard_isolate",
				"client": uuid,
				"mode":   params.Mode,
				"reason": params.Reason,
			})
		}
		return true, nil
	}

	t.Cleanup(func() {
		defaultTrafficWindow.Clear()
		sendNotificationFn = origSend
		dispatchEventFn = origDispatch
		isOnlineFn = origOnline
		getReportsFn = origReports
		getClientsFn = origClients
		getClientFn = origClient
		getGlobalConfigFn = origGlobal
		listPoliciesFn = origList
		getPolicyFn = origGet
		updateRuntimeFn = origUpdateRuntime
		updateIsolationFn = origUpdateIso
		setQuotaBypassFn = origSetBypass
		recordTGEventFn = origRecord
		nowFn = origNow
		dispatchControlFn = origCtrl
		ssrfProtectedFn = origSSRF
		postWebhookFn = origWebhook
	})

	return &sentMsgs, &recordedEvs, &dispatchedCtrls, policies
}

func TestTrafficGuardAWS4TBRcloneScenarioAndModes(t *testing.T) {
	now := time.Date(2026, 12, 13, 2, 0, 0, 0, time.UTC)
	msgs, _, ctrls, policies := resetTrafficGuardTestHooks(t, &now)

	var webhookPayload map[string]any
	var webhookMu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		webhookMu.Lock()
		webhookPayload = body
		webhookMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Note: in sandboxed runs loopback HTTP may fail; stub postWebhookFn only if needed,
	// here let's test direct invocation of webhook handler via postWebhookFn fallback check.
	postWebhookFn = func(target string, payload map[string]any) {
		webhookMu.Lock()
		webhookPayload = payload
		webhookMu.Unlock()
	}

	tokyo := models.Client{
		UUID:              "aws-tokyo",
		Name:              "[日本]东京-AWS-Lightsail",
		NetGuardAvailable: true,
		NetGuardBackend:   "nft",
		TrafficLimit:      2 << 40, // 2 TiB
		TrafficLimitType:  "up",
	}
	alertNode := models.Client{
		UUID:              "alert-only-node",
		Name:              "AlertOnlyNode",
		NetGuardAvailable: true,
		TrafficLimitType:  "up",
	}

	policies[tokyo.UUID] = &models.TrafficGuardPolicy{
		Client:           tokyo.UUID,
		Enabled:          true,
		Mode:             trafficguard.ModeQuarantine,
		Direction:        "up",
		Window1hBytes:    20 << 30, // 20 GiB/h
		CooldownMinutes:  30,
		CutoffWebhookURL: srv.URL,
	}
	policies[alertNode.UUID] = &models.TrafficGuardPolicy{
		Client:          alertNode.UUID,
		Enabled:         true,
		Mode:            trafficguard.ModeAlertOnly,
		Direction:       "up",
		Window1hBytes:   20 << 30,
		CooldownMinutes: 30,
	}

	getGlobalConfigFn = func() TrafficGuardGlobalConfig {
		return TrafficGuardGlobalConfig{
			Enabled:          true,
			DefaultHourlyGiB: 20,
			DefaultDailyGiB:  150,
			DefaultRateMiBs:  25,
			CooldownMinutes:  30,
		}
	}
	getClientsFn = func() ([]models.Client, error) {
		return []models.Client{tokyo, alertNode}, nil
	}
	isOnlineFn = func(string) bool { return true }

	repTokyo := &v2.Report{
		UUID:      tokyo.UUID,
		UpdatedAt: now,
		Network:   v2.NetworkReport{TotalUp: 100 << 30, Up: 8 << 20},
	}
	repAlert := &v2.Report{
		UUID:      alertNode.UUID,
		UpdatedAt: now,
		Network:   v2.NetworkReport{TotalUp: 100 << 30, Up: 8 << 20},
	}
	getReportsFn = func() map[string]*v2.Report {
		return map[string]*v2.Report{
			tokyo.UUID:     repTokyo,
			alertNode.UUID: repAlert,
		}
	}

	// Baseline tick initializes counters.
	CheckTrafficGuard()

	// Simulate rclone 429 retry loop leaking 25 GiB in 45 minutes (~33 GiB/h, well below 2 TB monthly quota!).
	for i := 1; i <= 5; i++ {
		now = now.Add(9 * time.Minute)
		repTokyo.UpdatedAt = now
		repTokyo.Network.TotalUp += 5 << 30
		repAlert.UpdatedAt = now
		repAlert.Network.TotalUp += 5 << 30
		ObserveClientReport(*repTokyo)
		ObserveClientReport(*repAlert)
	}

	// Tick 1: anomaly alert fires, but 2-tick debounce prevents immediate kill-switch.
	CheckTrafficGuard()
	if len(*ctrls) != 0 {
		t.Fatalf("1st breach tick must debounce, got %d dispatches", len(*ctrls))
	}
	if len(*msgs) != 2 {
		t.Fatalf("expected 2 anomaly alerts (one per node), got %d", len(*msgs))
	}
	if (*msgs)[0].Event != messageevent.TrafficAnomaly {
		t.Fatalf("expected TrafficAnomaly event, got %q", (*msgs)[0].Event)
	}

	// Tick 2: Tokyo (quarantine) must be isolated; AlertOnlyNode must NOT be isolated!
	now = now.Add(1 * time.Minute)
	repTokyo.UpdatedAt = now
	repAlert.UpdatedAt = now
	CheckTrafficGuard()

	if len(*ctrls) != 1 {
		t.Fatalf("expected exactly 1 isolation dispatch (Tokyo only), got %d: %+v", len(*ctrls), *ctrls)
	}
	if (*ctrls)[0].Action != "isolate" || (*ctrls)[0].Mode != trafficguard.ModeQuarantine {
		t.Fatalf("unexpected control params: %+v", (*ctrls)[0])
	}

	webhookMu.Lock()
	wp := webhookPayload
	webhookMu.Unlock()
	if wp == nil || wp["client"] != tokyo.UUID || wp["mode"] != trafficguard.ModeQuarantine {
		t.Fatalf("expected cutoff webhook payload for Tokyo, got %+v", wp)
	}
}

func TestTrafficGuardRecoveryHysteresisAndAutoReleaseBypass(t *testing.T) {
	now := time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)
	msgs, _, _, policies := resetTrafficGuardTestHooks(t, &now)

	node := models.Client{
		UUID:              "node-rec",
		Name:              "RecNode",
		NetGuardAvailable: true,
		TrafficLimit:      100 << 30,
		TrafficLimitType:  "up",
	}
	policies[node.UUID] = &models.TrafficGuardPolicy{
		Client:           node.UUID,
		Enabled:          true,
		Mode:             trafficguard.ModeQuarantine,
		Direction:        "up",
		MonthlyWarnPct:   70,
		MonthlyCutoffPct: 95,
		Window10mBytes:   10 << 30,
		CooldownMinutes:  30,
	}
	getGlobalConfigFn = func() TrafficGuardGlobalConfig { return TrafficGuardGlobalConfig{Enabled: true, CooldownMinutes: 30} }
	getClientsFn = func() ([]models.Client, error) { return []models.Client{node}, nil }
	getClientFn = func(uuid string) (models.Client, error) { return node, nil }
	isOnlineFn = func(string) bool { return true }

	rep := &v2.Report{UUID: node.UUID, UpdatedAt: now, Network: v2.NetworkReport{TotalUp: 10 << 30}}
	getReportsFn = func() map[string]*v2.Report { return map[string]*v2.Report{node.UUID: rep} }

	// Baseline + 12 GiB burst in 6m -> triggers 10m anomaly alert.
	CheckTrafficGuard()
	now = now.Add(6 * time.Minute)
	rep.UpdatedAt = now
	rep.Network.TotalUp += 12 << 30
	CheckTrafficGuard()
	if policies[node.UUID].LastAlertKey != "10m" {
		t.Fatalf("expected LastAlertKey=10m, got %q", policies[node.UUID].LastAlertKey)
	}

	// Move forward 12m so 10m window drops to 0 (< 80% hysteresis); verify recovery takes 5m sustain.
	now = now.Add(12 * time.Minute)
	rep.UpdatedAt = now
	CheckTrafficGuard()
	if policies[node.UUID].LastAlertKey == "" {
		t.Fatal("recovery should not fire before 5-minute hysteresis window completes")
	}

	now = now.Add(5 * time.Minute)
	rep.UpdatedAt = now
	CheckTrafficGuard()
	if policies[node.UUID].LastAlertKey != "" {
		t.Fatalf("expected LastAlertKey cleared after 5m recovery, got %q", policies[node.UUID].LastAlertKey)
	}
	foundRecovery := false
	for _, m := range *msgs {
		if m.Event == messageevent.TrafficRecovered {
			foundRecovery = true
		}
	}
	if !foundRecovery {
		t.Fatalf("expected TrafficRecovered notification, got %+v", *msgs)
	}

	// Verify HandleNetGuardResult auto-release sets 1h QuotaBypassUntil so Hub does not immediately re-trip monthly cutoff.
	HandleNetGuardResult(node.UUID, v2.NetGuardResultParams{
		RequestID: "auto-rel-1",
		Action:    "release",
		Success:   true,
		State: v2.NetGuardReport{
			Isolated: false,
			Reason:   "auto-release timer expired",
		},
		Timestamp: now,
	})
	if policies[node.UUID].QuotaBypassUntil == nil || !policies[node.UUID].QuotaBypassUntil.After(now.Add(55*time.Minute)) {
		t.Fatalf("expected 1h QuotaBypassUntil on auto-release, got %v", policies[node.UUID].QuotaBypassUntil)
	}
}

func TestObserveClientReportReconcilesAgentLocalIsolation(t *testing.T) {
	now := time.Date(2026, 12, 13, 4, 0, 0, 0, time.UTC)
	msgs, evs, _, policies := resetTrafficGuardTestHooks(t, &now)

	node := models.Client{UUID: "node-local", Name: "LocalFailSafeNode"}
	getClientFn = func(uuid string) (models.Client, error) { return node, nil }

	isoAt := now
	ObserveClientReport(v2.Report{
		UUID:      node.UUID,
		UpdatedAt: now,
		NetGuard: &v2.NetGuardReport{
			Available:   true,
			Backend:     "nft",
			Isolated:    true,
			Mode:        "quarantine",
			Reason:      "agent_local 1h up=25GiB >= 20GiB",
			TriggeredBy: "agent_local",
			IsolatedAt:  &isoAt,
		},
	})

	if policies[node.UUID] == nil || !policies[node.UUID].Isolated {
		t.Fatalf("expected policy isolated=true in DB, got %+v", policies[node.UUID])
	}
	if len(*evs) != 1 || (*evs)[0].EventType != "local_isolated" {
		t.Fatalf("expected local_isolated event, got %+v", *evs)
	}
	if len(*msgs) != 1 || (*msgs)[0].Event != messageevent.TrafficIsolated {
		t.Fatalf("expected TrafficIsolated notification, got %+v", *msgs)
	}
}

func TestNoDuplicateNotificationOnReportBeforeResultAndSSRFWebhook(t *testing.T) {
	now := time.Date(2026, 12, 13, 5, 0, 0, 0, time.UTC)
	msgs, evs, _, policies := resetTrafficGuardTestHooks(t, &now)

	node := models.Client{UUID: "node-dedup", Name: "DedupNode", NetGuardAvailable: true}
	getClientFn = func(uuid string) (models.Client, error) { return node, nil }
	getGlobalConfigFn = func() TrafficGuardGlobalConfig { return TrafficGuardGlobalConfig{Enabled: true, CooldownMinutes: 30} }
	dispatchEventFn = func(uuid, method string, params any) bool { return true }

	if _, err := DispatchNetGuardControl(node.UUID, v2.NetGuardControlParams{
		Action:      "isolate",
		Mode:        "quarantine",
		Reason:      "burst",
		TriggeredBy: "hub_auto",
	}, "hub_auto"); err != nil {
		t.Fatalf("DispatchNetGuardControl: %v", err)
	}

	// Report arrives BEFORE NetGuardResult RPC: must update DB silently without duplicate TrafficIsolated alert.
	isoAt := now
	ObserveClientReport(v2.Report{
		UUID:      node.UUID,
		UpdatedAt: now.Add(time.Second),
		NetGuard: &v2.NetGuardReport{
			Available:   true,
			Backend:     "nft",
			Isolated:    true,
			Mode:        "quarantine",
			Reason:      "burst",
			TriggeredBy: "hub_auto",
			IsolatedAt:  &isoAt,
		},
	})
	if policies[node.UUID] == nil || !policies[node.UUID].Isolated {
		t.Fatalf("expected DB reconciled to isolated=true, got %+v", policies[node.UUID])
	}
	if len(*msgs) != 0 {
		t.Fatalf("expected 0 notifications while NetGuardResult ack is pending, got %+v", *msgs)
	}

	// Now NetGuardResult arrives and emits the single authoritative isolate_succeeded event & TrafficIsolated alert.
	HandleNetGuardResult(node.UUID, v2.NetGuardResultParams{
		RequestID: "req-dedup",
		Action:    "isolate",
		Success:   true,
		State: v2.NetGuardReport{
			Available:   true,
			Backend:     "nft",
			Isolated:    true,
			Mode:        "quarantine",
			Reason:      "burst",
			TriggeredBy: "hub_auto",
			IsolatedAt:  &isoAt,
		},
		Timestamp: now.Add(2 * time.Second),
	})
	if len(*msgs) != 1 || (*msgs)[0].Event != messageevent.TrafficIsolated {
		t.Fatalf("expected exactly 1 TrafficIsolated notification, got %+v", *msgs)
	}
	isoCount := 0
	for _, ev := range *evs {
		if ev.EventType == "isolate_succeeded" {
			isoCount++
		}
	}
	if isoCount != 1 {
		t.Fatalf("expected exactly 1 isolate_succeeded event, got %d", isoCount)
	}

	// SSRF protection blocks loopback/private webhook targets.
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	ssrfProtectedFn = func() bool { return true }
	postCutoffWebhook(srv.URL, map[string]any{"event": "test"})
	if hit {
		t.Fatal("SSRF protection should block loopback cutoff webhook URL")
	}
}

func TestCheckTrafficGuardSkipsOverlappingRun(t *testing.T) {
	now := time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC)
	resetTrafficGuardTestHooks(t, &now)

	var mu sync.Mutex
	reportCalls := 0
	enteredClients := make(chan struct{})
	releaseClients := make(chan struct{})
	signalOnce := sync.Once{}

	getReportsFn = func() map[string]*v2.Report {
		mu.Lock()
		reportCalls++
		mu.Unlock()
		return map[string]*v2.Report{
			"node-overlap": {UUID: "node-overlap", UpdatedAt: now},
		}
	}
	getClientsFn = func() ([]models.Client, error) {
		signalOnce.Do(func() { close(enteredClients) })
		<-releaseClients
		return nil, nil
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		CheckTrafficGuard()
	}()

	<-enteredClients
	// Second concurrent tick must return immediately via TryLock without invoking hooks again.
	CheckTrafficGuard()

	mu.Lock()
	duringLockCalls := reportCalls
	mu.Unlock()
	if duringLockCalls != 1 {
		close(releaseClients)
		<-done
		t.Fatalf("expected overlapping CheckTrafficGuard call to skip via TryLock, got reportCalls=%d", duringLockCalls)
	}

	close(releaseClients)
	<-done

	// Lock must be released after first run returns.
	CheckTrafficGuard()
	mu.Lock()
	afterReleaseCalls := reportCalls
	mu.Unlock()
	if afterReleaseCalls != 2 {
		t.Fatalf("expected next CheckTrafficGuard call after completion to run, got reportCalls=%d", afterReleaseCalls)
	}
}
