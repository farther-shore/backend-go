package backend

import (
	"slices"
	"strings"

	"github.com/farther-shore/backend-go/internal/wire"
)

// EnvironmentSelector names one environment for [WithEnvironment]. Create one
// with [Production] or [Preview].
type EnvironmentSelector struct {
	kind selectorKind
	name string
}

type selectorKind int

const (
	selectProduction selectorKind = iota + 1
	selectPreview
)

// Production selects the production environment.
func Production() EnvironmentSelector { return EnvironmentSelector{kind: selectProduction} }

// Preview selects one preview environment by its name, slug or id. It never
// selects production or several environments, whatever name is given: [New]
// returns an error for an empty name, a wildcard, or a name for production. A
// name that fits two previews, such as one's name and another's slug, selects
// neither: their requests are refused with [ErrorCodeEnvironmentMismatch].
func Preview(name string) EnvironmentSelector {
	return EnvironmentSelector{kind: selectPreview, name: name}
}

// notOneName are the words that stand for several backends or environments.
// A client serves exactly the one it is bound to.
var notOneName = []string{"*", wire.ScopeAll}

// notOnePreview are the names a preview cannot have: words for several
// environments, and for production.
var notOnePreview = append([]string{
	"all-previews", wire.ScopeNonProduction, string(EnvironmentKindProduction), "prod",
}, notOneName...)

// isOneName reports whether name is the name of one thing: not empty, not
// padded with spaces, and none of the refused words in any case.
func isOneName(name string, refused []string) bool {
	return name != "" && strings.TrimSpace(name) == name && !slices.Contains(refused, strings.ToLower(name))
}

func (s EnvironmentSelector) valid() bool {
	return s.kind == selectProduction || (s.kind == selectPreview && isOneName(s.name, notOnePreview))
}

// target is the environment's name in the configuration request.
func (s EnvironmentSelector) target() string {
	if s.kind == selectPreview {
		return s.name
	}
	return string(EnvironmentKindProduction)
}

// serves reports whether a client limited to this environment serves the
// given one, out of the known ones. The zero selector is no limit. A name that
// fits several previews selects none of them, as it does on the platform.
//
// resolved says the platform already looked the name up, for a client that also
// names its backend. The client is then pinned to the environment id it
// answered, so the name is not compared again: the platform knows names the
// label does not carry, such as a pull request's.
func (s EnvironmentSelector) serves(label EnvironmentLabel, known []EnvironmentLabel, resolved bool) bool {
	switch s.kind {
	case selectProduction:
		return label.ID == nil
	case selectPreview:
		if resolved {
			return label.ID != nil
		}
		return s.names(label) && !slices.ContainsFunc(known, func(other EnvironmentLabel) bool {
			return s.names(other) && *other.ID != *label.ID
		})
	default:
		return true
	}
}

// names reports whether a preview goes by the selector's name.
func (s EnvironmentSelector) names(label EnvironmentLabel) bool {
	return label.ID != nil && (*label.ID == s.name || label.Slug == s.name || label.Name == s.name)
}

// WithBackend binds the client to one backend, by its slug or its id. It
// needs [WithEnvironment] beside it: together they name the one deployment
// this process serves, and the client loads the configuration of exactly that
// deployment.
//
//	backend.New(backend.WithBackend("api"), backend.WithEnvironment(backend.Production()))
//
// [New] returns an error for an empty name or a wildcard, and when no
// environment is given.
func WithBackend(name string) Option {
	return func(c *Client) {
		if !isOneName(name, notOneName) {
			c.configErr = newError(ErrorCodeInvalidConfiguration,
				"WithBackend needs the slug or id of one backend; empty names and wildcards are not allowed")
			return
		}
		c.backendTarget = name
	}
}

// WithEnvironment limits the client to one environment. A request or webhook
// for any other is refused with [ErrorCodeEnvironmentMismatch], as one outside
// the secret key's own scope is.
//
// Without this option the client serves every environment its secret key
// serves. The option can only narrow that: it never lets through an
// environment the key does not serve. With [WithBackend] it binds the client
// to one exact deployment.
//
//	backend.New(backend.WithEnvironment(backend.Preview("pr-41")))
//
// [New] returns an error for a selector that does not name one environment.
func WithEnvironment(environment EnvironmentSelector) Option {
	return func(c *Client) {
		if !environment.valid() {
			c.configErr = newError(ErrorCodeInvalidConfiguration,
				"WithEnvironment needs Production() or Preview(name) with the name, slug or id of one preview environment")
			return
		}
		c.environment = environment
	}
}

// deploymentIdentity is what a client serves, as its first configuration load
// says. It never changes while the process runs: a later load can add routes,
// not move the client to another backend or environment.
type deploymentIdentity struct {
	businessID string
	backendID  string
	// oneEnvironment is true when the configuration names a single
	// environment; environmentID is then its id, nil for production.
	oneEnvironment bool
	environmentID  *string
	// epoch is the environment's version, nil when the platform did not say.
	epoch *int64
}

// identityOf reads the identity a configuration describes. hasTarget says the
// client asked for one exact deployment.
func identityOf(config *bootstrapResponse, hasTarget bool) deploymentIdentity {
	identity := deploymentIdentity{
		businessID: config.Business.ID, backendID: config.Backend.ID, epoch: config.Environment.Epoch,
	}
	scope := config.Environment.Scope
	switch {
	case hasTarget, config.Environment.Epoch != nil, strings.HasPrefix(scope, wire.ScopeEnvironmentPrefix):
		identity.oneEnvironment, identity.environmentID = true, config.Environment.ID
	case scope == string(EnvironmentKindProduction):
		identity.oneEnvironment = true
	}
	return identity
}

// keptBy reports whether a later configuration still describes this identity.
func (i deploymentIdentity) keptBy(next deploymentIdentity) bool {
	if next.businessID != i.businessID || next.backendID != i.backendID {
		return false
	}
	if i.oneEnvironment && (!next.oneEnvironment || !sameID(next.environmentID, i.environmentID)) {
		return false
	}
	return i.epoch == nil || (next.epoch != nil && *next.epoch == *i.epoch)
}

// check refuses a signed request made for another backend, environment or
// environment version.
func (i deploymentIdentity) check(backendID string, environmentID *string, epoch int64) error {
	if backendID != i.backendID {
		return newError(ErrorCodeRouteMismatch, "signed backend-id does not match this backend")
	}
	if i.oneEnvironment && !sameID(environmentID, i.environmentID) {
		return newError(ErrorCodeEnvironmentMismatch, "signed environment-id does not match the one environment this client serves")
	}
	if i.epoch != nil && epoch != *i.epoch {
		return newError(ErrorCodeEnvironmentMismatch, "signed environment-epoch does not match the version of the environment this client serves")
	}
	return nil
}
