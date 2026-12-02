package backend_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/backendtest"
)

// store stands in for one environment's database.
type store struct {
	mu   sync.Mutex
	rows []string
}

func (s *store) insert(row string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows = append(s.rows, row)
}

// One process with one key serves production and every preview, and picks
// each request's and each webhook's database from the verified environment.
// The same organization and record ids arrive in every environment at once;
// each write must land in its own environment's store and nowhere else.
func TestEachEnvironmentReachesOnlyItsOwnDatabase(t *testing.T) {
	platform := backendtest.NewPlatform(t,
		backendtest.WithPreviewBranch("env_1", "pr-41", "feature/checkout"),
		backendtest.WithPreviewBranch("env_2", "pr-42", "feature/search"))

	// Keyed the two ways the documentation shows: by slug, and by branch.
	bySlug := map[string]*store{"production": {}, "pr-41": {}, "pr-42": {}}
	byBranch := map[string]*store{"production": {}, "feature/checkout": {}, "feature/search": {}}
	pick := func(environment backend.Environment) (*store, *store, error) {
		branch := "production"
		if !environment.IsProduction {
			if environment.Branch == nil {
				return nil, nil, fmt.Errorf("no branch for %s", environment.Slug)
			}
			branch = *environment.Branch
		}
		slugStore, branchStore := bySlug[environment.Slug], byBranch[branch]
		if slugStore == nil || branchStore == nil {
			return nil, nil, fmt.Errorf("no database for %s", environment.Slug)
		}
		return slugStore, branchStore, nil
	}
	// Each row records the environment it was signed for, so a write that
	// reaches another environment's store is visible even when the counts
	// still balance.
	write := func(environment backend.Environment, signedFor, row string) error {
		slugStore, branchStore, err := pick(environment)
		if err != nil {
			return err
		}
		slugStore.insert(signedFor + "|" + row)
		branchStore.insert(signedFor + "|" + row)
		return nil
	}
	signedFor := func(header http.Header) string { return header.Get("X-Test-Environment") }

	fs := platform.Client(backend.WithWebhookHandler(backend.WebhookEventTypeCustomerCreated,
		func(_ context.Context, event *backend.WebhookEvent) error {
			// The event id carries the environment the test signed it for.
			intended, _, _ := strings.Cut(event.ID, "/")
			return write(event.Environment, intended, "webhook:"+event.ID)
		}))
	handler := fs.Middleware(fs.Handler(func(c *backend.Context, w http.ResponseWriter, r *http.Request) error {
		return write(c.Environment, signedFor(r.Header), "request:"+c.Principal.OrgID+":"+r.URL.Query().Get("record"))
	}))

	environments := []string{"", "env_1", "env_2"}
	// The slug and the branch each environment's writes must land under.
	owner := map[string]string{"": "production", "env_1": "pr-41", "env_2": "pr-42"}
	branchOf := map[string]string{"production": "production", "pr-41": "feature/checkout", "pr-42": "feature/search"}
	const rounds = 40
	var wg sync.WaitGroup
	for round := range rounds {
		for _, id := range environments {
			wg.Add(2)
			go func() {
				defer wg.Done()
				req := httptest.NewRequest("POST", fmt.Sprintf("/v1/widgets?record=%d", round), strings.NewReader("{}"))
				options := []backendtest.SignOption{backendtest.Member("org_1", "mem_1")}
				if id != "" {
					options = append(options, backendtest.Environment(id))
				}
				platform.Sign(req, options...)
				req.Header.Set("X-Test-Environment", owner[id])
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, req)
				if recorder.Code != http.StatusOK {
					t.Errorf("request in %q: %d %s", id, recorder.Code, recorder.Body)
				}
			}()
			go func() {
				defer wg.Done()
				options := []backendtest.WebhookOption{backendtest.WebhookID(fmt.Sprintf("%s/evt_%d", owner[id], round))}
				if id != "" {
					options = append(options, backendtest.WebhookEnvironment(id))
				}
				req := platform.Webhook(backend.WebhookEventTypeCustomerCreated,
					map[string]any{"customerId": "cus_1", "createdAt": "2026-11-30T00:00:00Z"}, options...)
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, req)
				if recorder.Code != http.StatusOK {
					t.Errorf("webhook in %q: %d %s", id, recorder.Code, recorder.Body)
				}
			}()
		}
	}
	wg.Wait()

	// Every environment saw the same ids, so a row count above its own share
	// means another environment's write arrived here.
	for name, stores := range map[string]map[string]*store{"slug": bySlug, "branch": byBranch} {
		for key, s := range stores {
			if len(s.rows) != 2*rounds {
				t.Errorf("database keyed by %s %q holds %d rows; want %d", name, key, len(s.rows), 2*rounds)
			}
			for _, row := range s.rows {
				intended, _, _ := strings.Cut(row, "|")
				want := intended
				if name == "branch" {
					want = branchOf[intended]
				}
				if want != key {
					t.Errorf("database keyed by %s %q holds a row written for %q: %s", name, key, intended, row)
				}
			}
		}
	}
}

// An environment with no database configured is an error in the application,
// never a quiet fallback to production.
func TestAnEnvironmentWithoutADatabaseIsRefusedByTheApplication(t *testing.T) {
	platform := backendtest.NewPlatform(t, backendtest.WithPreviewBranch("env_9", "pr-9", "feature/new"))
	databases := map[string]*store{"production": {}}
	fs := platform.Client()
	handler := fs.Middleware(fs.Handler(func(c *backend.Context, _ http.ResponseWriter, _ *http.Request) error {
		db, ok := databases[c.Environment.Slug]
		if !ok {
			return fmt.Errorf("database not configured: %s", c.Environment.Slug)
		}
		db.insert("row")
		return nil
	}))
	req := httptest.NewRequest("POST", "/v1/widgets", strings.NewReader("{}"))
	platform.Sign(req, backendtest.Member("org_1", "mem_1"), backendtest.Environment("env_9"))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusInternalServerError {
		t.Errorf("status = %d; want the application's own error", recorder.Code)
	}
	if len(databases["production"].rows) != 0 {
		t.Error("a preview request wrote to the production database")
	}
}
