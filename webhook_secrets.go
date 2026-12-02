package backend

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/farther-shore/backend-go/internal/wire"
)

type webhookSecretCache struct {
	mu         sync.Mutex
	secrets    *webhookSecretsResponse
	expiresAt  time.Time
	lastForced time.Time
	inflight   flight[*webhookSecretsResponse]
}

type webhookSecretsResponse struct {
	Secrets []struct {
		Secret                  string            `json:"secret"`
		Scope                   string            `json:"scope"`
		EnvironmentIDs          []json.RawMessage `json:"environmentIds"`
		PreviousSecret          string            `json:"previousSecret"`
		PreviousSecretExpiresAt string            `json:"previousSecretExpiresAt"`
	} `json:"secrets"`
	RefreshAfterSeconds float64 `json:"refreshAfterSeconds"`
}

var webhookScopePattern = regexp.MustCompile(`^(all|production|non-production|kind:[^:]+|env:.+)$`)

// webhookSecrets returns the signing secrets. force reloads them, at most
// once every ten seconds, when a delivery does not match the cached ones.
func (c *Client) webhookSecrets(force bool) ([]webhookSecret, error) {
	cache := &c.webhookCache
	now := c.now()
	cache.mu.Lock()
	cached := cache.secrets
	usable := cached != nil && now.Before(cache.expiresAt)
	if force {
		usable = cached != nil && now.Sub(cache.lastForced) < webhookForcedRefresh
		if !usable {
			cache.lastForced = now
		}
	}
	cache.mu.Unlock()
	if usable {
		return flattenWebhookSecrets(cached, now)
	}

	loaded, err := cache.inflight.do(c.fetchWebhookSecrets)
	if err != nil {
		return nil, err
	}
	fetchedAt := c.now()
	lifetime := time.Duration(max(0, loaded.RefreshAfterSeconds) * float64(time.Second))
	cache.mu.Lock()
	cache.secrets, cache.expiresAt = loaded, fetchedAt.Add(min(lifetime, webhookSecretsMaxCache))
	cache.mu.Unlock()
	return flattenWebhookSecrets(loaded, fetchedAt)
}

func (c *Client) fetchWebhookSecrets() (*webhookSecretsResponse, error) {
	unavailable := func(format string, args ...any) error {
		return newError(ErrorCodeWebhookSecretsUnavailable, format, args...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), webhookSecretsDeadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiURL+wire.WebhookSecretsPath, nil)
	if err != nil {
		return nil, unavailable("%w", err)
	}
	req.Header.Set(wire.HeaderAuthorization, wire.BearerPrefix+c.secretKey)
	req.Header.Set(wire.HeaderAccept, wire.ContentTypeJSON)
	res, err := c.http.Do(req)
	if err != nil {
		return nil, unavailable("webhook signing secrets could not be read: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, unavailable("webhook signing secrets could not be read (HTTP %d); check that the secret key may read webhook secrets", res.StatusCode)
	}
	data, err := readBounded(res.Body)
	if err != nil {
		return nil, unavailable("%w", err)
	}
	var body webhookSecretsResponse
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, unavailable("%w", err)
	}
	return &body, nil
}

func flattenWebhookSecrets(body *webhookSecretsResponse, now time.Time) ([]webhookSecret, error) {
	invalid := newError(ErrorCodeWebhookSecretsUnavailable,
		"webhook signing secret authorization is missing or invalid")
	var secrets []webhookSecret
	for _, entry := range body.Secrets {
		if !webhookScopePattern.MatchString(entry.Scope) || entry.EnvironmentIDs == nil {
			return nil, invalid
		}
		ids := make([]*string, 0, len(entry.EnvironmentIDs))
		for _, raw := range entry.EnvironmentIDs {
			id, ok := nullableString(raw)
			if !ok || (id != nil && *id == "") {
				return nil, invalid
			}
			ids = append(ids, id)
		}
		secrets = append(secrets, webhookSecret{Secret: entry.Secret, Scope: entry.Scope, EnvironmentIDs: ids})
		if entry.PreviousSecret != "" {
			if expires, err := time.Parse(time.RFC3339, entry.PreviousSecretExpiresAt); err == nil && expires.After(now) {
				secrets = append(secrets, webhookSecret{Secret: entry.PreviousSecret, Scope: entry.Scope, EnvironmentIDs: ids})
			}
		}
	}
	if len(secrets) == 0 {
		return nil, newError(ErrorCodeWebhookSecretMissing,
			"no webhook signing secret is available for this key; bind a backend URL or create a webhook endpoint within the key's scope")
	}
	return secrets, nil
}
