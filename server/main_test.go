package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// newTestApp creates an App backed by a temporary database with auth disabled
// and background polling of newly added hosts turned off.
func newTestApp(t *testing.T) (*App, *sql.DB) {
	t.Helper()

	db, err := initDB(filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("initializing test database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	return &App{
		DB:                    db,
		AdminUser:             "admin",
		DisableBackgroundPoll: true,
	}, db
}

func insertHost(t *testing.T, db *sql.DB, name, url, token string) int {
	t.Helper()
	res, err := db.Exec("INSERT INTO hosts (name, url, token) VALUES (?, ?, ?)", name, url, token)
	if err != nil {
		t.Fatalf("inserting host: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("reading host id: %v", err)
	}
	return int(id)
}

func serve(t *testing.T, handler http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func hostBody(name, url, token string) string {
	return fmt.Sprintf(`{"name":%q,"url":%q,"token":%q}`, name, url, token)
}

func decodeJSON[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var value T
	if err := json.NewDecoder(rec.Body).Decode(&value); err != nil {
		t.Fatalf("decoding response %q: %v", rec.Body.String(), err)
	}
	return value
}

func countRows(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("counting rows: %v", err)
	}
	return n
}

func TestCheckHealth(t *testing.T) {
	t.Run("healthy", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/healthz" {
				t.Errorf("path = %q, want /healthz", r.URL.Path)
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		if err := checkHealth(srv.URL + "/healthz"); err != nil {
			t.Fatalf("checkHealth returned an error: %v", err)
		}
	})

	t.Run("unhealthy", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer srv.Close()

		if err := checkHealth(srv.URL + "/healthz"); err == nil {
			t.Fatal("expected an error for a 500 response")
		}
	})

	t.Run("unreachable", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		url := srv.URL + "/healthz"
		srv.Close()

		if err := checkHealth(url); err == nil {
			t.Fatal("expected an error for a closed server")
		}
	})
}
