package management_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/magicvr/cpa-grok-panel/internal/application"
	"github.com/magicvr/cpa-grok-panel/internal/domain"
	stateinfra "github.com/magicvr/cpa-grok-panel/internal/infrastructure/state"
	"github.com/magicvr/cpa-grok-panel/internal/management"
)

func TestQuotaSaveDoesNotRevertNewerServerProbe(t *testing.T) {
	serverProbeAt := time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC)
	store := stateinfra.OpenMemory(serverProbeAt)
	if err := store.Update(func(snapshot *stateinfra.Snapshot) error {
		snapshot.Accounts["a1"] = domain.AccountState{
			Quota: domain.QuotaSnapshot{
				Plan: "Free", ProbeStatus: domain.ProbeStatusInvalid, ProbeHTTP: 401, ProbeAt: serverProbeAt,
			},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	router := management.NewRouter(application.NewAccountsService(fakeLister{}, store, time.Now), store)

	// 1. Plan refresh without probe fields keeps the server probe untouched.
	body := []byte(`{"auth_index":"a1","quota":{"plan":"SuperGrok","used":10,"limit":100,"source":"billing"}}`)
	response := router.Handle(management.Request{Method: "POST", Path: management.APIPrefix + "/accounts/quota", Body: body})
	if response.StatusCode != 200 {
		t.Fatalf("status=%d body=%s", response.StatusCode, response.Body)
	}
	quota := store.View().Accounts["a1"].Quota
	if quota.Plan != "SuperGrok" || quota.ProbeStatus != domain.ProbeStatusInvalid || !quota.ProbeAt.Equal(serverProbeAt) {
		t.Fatalf("probe fields lost on plan refresh: %+v", quota)
	}

	// 2. A stale client probe echo (older probe_at) must not overwrite the newer server probe.
	stale := serverProbeAt.Add(-time.Hour).Format(time.RFC3339)
	body = []byte(fmt.Sprintf(`{"auth_index":"a1","quota":{"plan":"SuperGrok","source":"billing","probe_status":"live","probe_http":200,"probe_at":%q}}`, stale))
	response = router.Handle(management.Request{Method: "POST", Path: management.APIPrefix + "/accounts/quota", Body: body})
	if response.StatusCode != 200 {
		t.Fatalf("status=%d body=%s", response.StatusCode, response.Body)
	}
	quota = store.View().Accounts["a1"].Quota
	if quota.ProbeStatus != domain.ProbeStatusInvalid || !quota.ProbeAt.Equal(serverProbeAt) {
		t.Fatalf("stale client probe overwrote newer server probe: %+v", quota)
	}

	// 3. A genuinely newer client probe wins.
	fresh := serverProbeAt.Add(time.Hour).Format(time.RFC3339)
	body = []byte(fmt.Sprintf(`{"auth_index":"a1","quota":{"plan":"SuperGrok","source":"billing","probe_status":"live","probe_http":200,"probe_at":%q}}`, fresh))
	response = router.Handle(management.Request{Method: "POST", Path: management.APIPrefix + "/accounts/quota", Body: body})
	if response.StatusCode != 200 {
		t.Fatalf("status=%d body=%s", response.StatusCode, response.Body)
	}
	quota = store.View().Accounts["a1"].Quota
	if quota.ProbeStatus != domain.ProbeStatusLive || quota.ProbeAt.Format(time.RFC3339) != fresh {
		t.Fatalf("newer client probe rejected: %+v", quota)
	}
}

func TestSettingsRejectExplicitZeroForNonLivePriorities(t *testing.T) {
	store := stateinfra.OpenMemory(time.Now().UTC())
	router := management.NewRouter(application.NewAccountsService(fakeLister{}, store, time.Now), store)

	response := router.Handle(management.Request{
		Method: "PUT", Path: management.APIPrefix + "/settings",
		Body: []byte(`{"priority_dead":0}`),
	})
	if response.StatusCode != 400 {
		t.Fatalf("priority_dead=0 accepted: status=%d body=%s", response.StatusCode, response.Body)
	}

	// priority_live legitimately supports 0.
	response = router.Handle(management.Request{
		Method: "PUT", Path: management.APIPrefix + "/settings",
		Body: []byte(`{"priority_live":0}`),
	})
	if response.StatusCode != 200 {
		t.Fatalf("priority_live=0 rejected: status=%d body=%s", response.StatusCode, response.Body)
	}
}
