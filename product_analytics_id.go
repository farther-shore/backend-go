package backend

import "crypto/sha256"

func deriveProductAnalyticsID(domain, name, dedupeKey string) (string, error) {
	b, err := eventJSON([]string{name, dedupeKey})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(append([]byte(domain), b...))
	return encodeEventID(digest[:16]), nil
}
