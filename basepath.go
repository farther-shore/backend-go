package backend

import (
	"regexp"
	"strings"
)

// basePathPattern matches whole path segments of printable ASCII, with no
// trailing slash, query or fragment.
var basePathPattern = regexp.MustCompile(`^(/[^\x00-\x20/?#\x7f-\x{10ffff}]+)+$`)

func isBasePath(path string) bool {
	return basePathPattern.MatchString(path) &&
		!strings.Contains(path+"/", "/./") && !strings.Contains(path+"/", "/../")
}

// WithBasePath names the path of this backend's origin, when it has one and
// your host passes it on: "/api" for a backend bound at
// https://example.com/api.
//
// The gateway signs the path your customer called, /v1/widgets. The client
// removes the prefix from the path your app receives, /api/v1/widgets, before
// it checks the signature, recognises a webhook or compares routes. Your
// router still sees the path as it was received. Leave the option out when
// your host already removes the prefix.
//
// Write the path as it appears in the URL, percent-encoded: "/caf%C3%A9", not
// "/café". [New] returns an error for a path with a character outside printable
// ASCII, and for one that does not start with a slash or that ends with one.
func WithBasePath(path string) Option {
	return func(c *Client) {
		if !isBasePath(path) {
			c.configErr = newError(ErrorCodeInvalidConfiguration,
				"WithBasePath needs the path of this backend's origin, percent-encoded as in the URL, such as /api or /caf%%C3%%A9: "+
					"it starts with a slash and does not end with one")
			return
		}
		c.basePath = path
	}
}

// PublicPath returns the path your customer called, for a path your app
// received: the same path without the prefix [WithBasePath] names. An adapter
// compares it with [WebhookPath]. Pass [Client.VerifyRequest] the path as
// received; it does this itself.
func (c *Client) PublicPath(path string) string {
	rest, found := strings.CutPrefix(path, c.basePath)
	switch {
	case c.basePath == "" || !found:
		return path
	case rest == "":
		return "/"
	case rest[0] == '/':
		return rest
	default:
		return path
	}
}
