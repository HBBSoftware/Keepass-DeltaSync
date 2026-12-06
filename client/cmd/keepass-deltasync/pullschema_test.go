// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"gitlab.com/Star95/keepass-deltasync/client/internal/api"
	"gitlab.com/Star95/keepass-deltasync/client/internal/config"
)

// pullFrom kører pullChanges mod en server uden ændringer og returnerer det
// since= klienten bad om.
func pullFrom(t *testing.T, db *config.Database, full bool) string {
	t.Helper()
	var since string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		since = r.URL.Query().Get("since")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"current_seq":42,"entries":[]}`))
	}))
	defer srv.Close()
	e := &runEnv{
		ctx:      context.Background(),
		client:   api.New(srv.URL),
		cfg:      &config.Config{},
		db:       db,
		quiet:    true,
		fullPull: full,
	}
	if _, _, _, err := e.pullChanges(); err != nil {
		t.Fatal(err)
	}
	return since
}

// En enhed der pullede entries med en klient før 1.10.4 smed ikonbillederne
// væk og rykkede last_seq forbi dem. Første pull med en nyere klient skal
// derfor hente alt én gang — og derefter ikke igen (#7).
func TestPullSchemaUpgradeFetchesEverythingOnce(t *testing.T) {
	db := &config.Database{Name: "t", RemoteID: "r", LastSeq: 40}
	if got := pullFrom(t, db, false); got != "0" {
		t.Fatalf("first pull after upgrade: since=%s, want 0", got)
	}
	if db.PullSchema != currentPullSchema {
		t.Fatalf("PullSchema = %d, want %d", db.PullSchema, currentPullSchema)
	}
	db.LastSeq = 42
	if got := pullFrom(t, db, false); got != "42" {
		t.Fatalf("second pull: since=%s, want 42", got)
	}
}

func TestPullFullIgnoresLastSeq(t *testing.T) {
	db := &config.Database{Name: "t", RemoteID: "r", LastSeq: 40, PullSchema: currentPullSchema}
	if got := pullFrom(t, db, true); got != "0" {
		t.Fatalf("--full: since=%s, want 0", got)
	}
	if got := pullFrom(t, db, false); got != "40" {
		t.Fatalf("normal pull: since=%s, want 40", got)
	}
}
