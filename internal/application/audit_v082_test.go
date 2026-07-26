package application_test

import (
	"errors"
	"testing"
	"time"

	"github.com/magicvr/cpa-grok-panel/internal/application"
	"github.com/magicvr/cpa-grok-panel/internal/cpaabi"
	"github.com/magicvr/cpa-grok-panel/internal/domain"
	stateinfra "github.com/magicvr/cpa-grok-panel/internal/infrastructure/state"
)

func TestHealRetriesAfterHostFailure(t *testing.T) {
	store := stateinfra.OpenMemory(time.Now().UTC())
	if err := store.Update(func(snapshot *stateinfra.Snapshot) error {
		snapshot.Accounts["idx-heal"] = domain.AccountState{
			ExactFileName: "xai-heal.json",
			Quota:         domain.QuotaSnapshot{ProbeStatus: domain.ProbeStatusLive},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	host := &accountHost{
		files:     []domain.AuthFile{xaiFile("idx-heal", "xai-heal.json", -10)},
		documents: map[string]cpaabi.AuthDocument{"idx-heal": {"priority": -10, "disabled": false}},
	}
	settings := application.DefaultSettings()
	accounts := application.NewAccountsService(host, store, time.Now, settings)
	worker := application.NewDemotionWorker(accounts, store, settings)

	host.saveError = errors.New("host down")
	worker.Enqueue("idx-heal")
	worker.ProcessPending()
	if host.files[0].Priority != -10 {
		t.Fatalf("priority written despite host failure: %d", host.files[0].Priority)
	}

	// The heal must survive the failure and succeed on the next pass.
	host.saveError = nil
	worker.ProcessPending()
	if host.files[0].Priority != settings.PriorityLive {
		t.Fatalf("heal not retried: priority=%d want=%d", host.files[0].Priority, settings.PriorityLive)
	}
}

func TestHealSupersededByNonLiveStatusIsDropped(t *testing.T) {
	store := stateinfra.OpenMemory(time.Now().UTC())
	if err := store.Update(func(snapshot *stateinfra.Snapshot) error {
		snapshot.Accounts["idx-heal"] = domain.AccountState{
			ExactFileName: "xai-heal.json",
			Quota:         domain.QuotaSnapshot{ProbeStatus: domain.ProbeStatusInvalid, ProbeHTTP: 401},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	host := &accountHost{
		files:     []domain.AuthFile{xaiFile("idx-heal", "xai-heal.json", -50)},
		documents: map[string]cpaabi.AuthDocument{"idx-heal": {"priority": -50, "disabled": false}},
	}
	accounts := application.NewAccountsService(host, store, time.Now, application.DefaultSettings())
	worker := application.NewDemotionWorker(accounts, store, application.DefaultSettings())

	worker.Enqueue("idx-heal")
	worker.ProcessPending()
	if host.files[0].Priority != -50 || host.savedName != "" {
		t.Fatalf("superseded heal still wrote: priority=%d saved=%q", host.files[0].Priority, host.savedName)
	}
}

type watchProbeEnqueuerMock struct {
	probes      []string
	watchProbes []string
}

func (mock *watchProbeEnqueuerMock) EnqueueProbe(authIndex string) {
	mock.probes = append(mock.probes, authIndex)
}

func (mock *watchProbeEnqueuerMock) EnqueueWatchProbe(authIndex string) {
	mock.watchProbes = append(mock.watchProbes, authIndex)
}

type plainProbeEnqueuerMock struct{ probes []string }

func (mock *plainProbeEnqueuerMock) EnqueueProbe(authIndex string) {
	mock.probes = append(mock.probes, authIndex)
}

type watchApplierMock struct{ calls []string }

func (mock *watchApplierMock) ApplyAliveStatus(authIndex, status string, clearDebt bool) (domain.AccountView, error) {
	mock.calls = append(mock.calls, authIndex+":"+status)
	return domain.AccountView{}, nil
}

func failure401Event(authIndex, requestID string, occurredAt time.Time) domain.UsageEvent {
	return domain.UsageEvent{
		AuthIndex: authIndex, RequestID: requestID, OccurredAt: occurredAt,
		Outcome: "failure", StatusCode: 401, Provider: "xai", AuthType: "oauth",
	}
}

func TestUsageHandleEnqueuesWatchProbeAsync(t *testing.T) {
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC)
	store := stateinfra.OpenMemory(now)
	service := application.NewUsageServiceWithDemotion(store, func() time.Time { return now }, application.DefaultSettings(), nil)
	enqueuer := &watchProbeEnqueuerMock{}
	applier := &watchApplierMock{}
	service.SetProbeEnqueuer(enqueuer)
	service.SetWatchApplier(applier)

	if _, err := service.Handle(failure401Event("a1", "r1", now)); err != nil {
		t.Fatal(err)
	}
	result, err := service.Handle(failure401Event("a1", "r2", now.Add(time.Minute)))
	if err != nil {
		t.Fatal(err)
	}
	if !result.WatchRequested || !result.ProbeRequested {
		t.Fatalf("result=%+v", result)
	}
	if len(enqueuer.watchProbes) != 1 || enqueuer.watchProbes[0] != "a1" {
		t.Fatalf("watch probe not enqueued: %+v", enqueuer.watchProbes)
	}
	// Async path must neither call the applier inline nor double-enqueue a probe.
	if len(applier.calls) != 0 {
		t.Fatalf("watch applied synchronously: %+v", applier.calls)
	}
	if len(enqueuer.probes) != 0 {
		t.Fatalf("probe double-enqueued: %+v", enqueuer.probes)
	}
}

func TestUsageHandleFallsBackToInlineWatchForPlainEnqueuer(t *testing.T) {
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC)
	store := stateinfra.OpenMemory(now)
	service := application.NewUsageServiceWithDemotion(store, func() time.Time { return now }, application.DefaultSettings(), nil)
	enqueuer := &plainProbeEnqueuerMock{}
	applier := &watchApplierMock{}
	service.SetProbeEnqueuer(enqueuer)
	service.SetWatchApplier(applier)

	if _, err := service.Handle(failure401Event("a1", "r1", now)); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Handle(failure401Event("a1", "r2", now.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	if len(applier.calls) != 1 || applier.calls[0] != "a1:"+domain.ProbeStatusWatch {
		t.Fatalf("inline watch not applied: %+v", applier.calls)
	}
	if len(enqueuer.probes) != 1 || enqueuer.probes[0] != "a1" {
		t.Fatalf("probe not enqueued: %+v", enqueuer.probes)
	}
}

func TestDecideAutoWatchProbe(t *testing.T) {
	cases := []struct {
		name       string
		state      domain.AccountState
		applyWatch bool
		probe      bool
	}{
		{"healed live", domain.AccountState{Quota: domain.QuotaSnapshot{ProbeStatus: domain.ProbeStatusLive}}, false, false},
		{"live with failures", domain.AccountState{
			Quota:   domain.QuotaSnapshot{ProbeStatus: domain.ProbeStatusLive},
			Failure: domain.FailureState{ConsecutiveAttributedFailures: 2},
		}, true, true},
		{"unknown", domain.AccountState{Failure: domain.FailureState{ConsecutiveAttributedFailures: 2}}, true, true},
		{"already invalid keeps worse tier", domain.AccountState{
			Quota:   domain.QuotaSnapshot{ProbeStatus: domain.ProbeStatusInvalid, ProbeHTTP: 401},
			Failure: domain.FailureState{ConsecutiveAttributedFailures: 2},
		}, false, true},
		{"already watch", domain.AccountState{
			Quota:   domain.QuotaSnapshot{ProbeStatus: domain.ProbeStatusWatch},
			Failure: domain.FailureState{ConsecutiveAttributedFailures: 2},
		}, false, true},
		{"dead frozen", domain.AccountState{
			Quota:   domain.QuotaSnapshot{ProbeStatus: domain.ProbeStatusDead, ProbeHTTP: 403},
			Failure: domain.FailureState{ConsecutiveAttributedFailures: 2},
		}, false, false},
	}
	for _, testCase := range cases {
		applyWatch, probe := application.DecideAutoWatchProbe(testCase.state)
		if applyWatch != testCase.applyWatch || probe != testCase.probe {
			t.Fatalf("%s: applyWatch=%t probe=%t want %t/%t", testCase.name, applyWatch, probe, testCase.applyWatch, testCase.probe)
		}
	}
}

func TestDailyResetClearsDebtScore(t *testing.T) {
	now := time.Date(2026, 7, 26, 1, 0, 0, 0, time.UTC)
	store := stateinfra.OpenMemory(now)
	settings := application.DefaultSettings()
	settings.DailyUsageResetEnabled = true
	settings.DailyUsageResetTime = "00:00"
	if err := store.Update(func(snapshot *stateinfra.Snapshot) error {
		snapshot.Settings = &settings
		snapshot.Accounts["a1"] = domain.AccountState{
			Failure: domain.FailureState{DebtScore: 1.4, ConsecutiveAttributedFailures: 2},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	worker := application.NewUsageResetWorkerWithClock(store, settings, func() time.Time { return now }, time.UTC)
	reset, err := worker.RunOnce()
	if err != nil || !reset {
		t.Fatalf("reset=%t err=%v", reset, err)
	}
	failure := store.View().Accounts["a1"].Failure
	if failure.DebtScore != 0 || failure.ConsecutiveAttributedFailures != 0 {
		t.Fatalf("failure not cleared: %+v", failure)
	}
}
