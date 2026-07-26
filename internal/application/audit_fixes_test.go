package application_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/magicvr/cpa-grok-panel/internal/application"
	"github.com/magicvr/cpa-grok-panel/internal/cpaabi"
	"github.com/magicvr/cpa-grok-panel/internal/domain"
	stateinfra "github.com/magicvr/cpa-grok-panel/internal/infrastructure/state"
)

func TestParseUsageEventKeepsCancelledOutcome(t *testing.T) {
	event, err := application.ParseUsageEvent([]byte(`{"auth_index":"a1","outcome":"cancelled","failed":false}`))
	if err != nil {
		t.Fatal(err)
	}
	if event.Outcome != "cancelled" {
		t.Fatalf("outcome=%q, want cancelled preserved over failed=false", event.Outcome)
	}

	event, err = application.ParseUsageEvent([]byte(`{"auth_index":"a1","outcome":"cancelled","failed":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if event.Outcome != "failure" {
		t.Fatalf("outcome=%q, want explicit failed=true to win", event.Outcome)
	}
}

func TestResignSucceedsWhenEndpointReturnsSameAccessToken(t *testing.T) {
	store := stateinfra.OpenMemory(time.Now().UTC())
	host := &accountHost{
		files: []domain.AuthFile{xaiFile("idx-same", "xai-same.json", 5)},
		documents: map[string]cpaabi.AuthDocument{
			"idx-same": {
				"access_token":  "still-valid-access",
				"refresh_token": "rt-old",
				"priority":      5,
			},
		},
	}
	service := application.NewAccountsService(host, store, time.Now().UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "still-valid-access",
			"refresh_token": "rt-new",
			"expires_in":    3600,
			"token_type":    "Bearer",
		})
	}))
	defer server.Close()
	service.SetTokenRefresher(&application.HTTPTokenRefresher{URL: server.URL, Client: server.Client()})

	if _, err := service.Resign("idx-same", "xai-same.json"); err != nil {
		t.Fatalf("Resign with unrotated access_token must succeed: %v", err)
	}
	document := host.documents["idx-same"]
	if document["access_token"] != "still-valid-access" || document["refresh_token"] != "rt-new" {
		t.Fatalf("saved document=%#v", document)
	}
}
