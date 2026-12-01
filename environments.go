package backend

import "net/http"

// EnvironmentSelector names environments for [WithEnvironments]. Create one
// with [Production], [Preview] or [AllPreviews].
type EnvironmentSelector struct {
	kind selectorKind
	name string
}

type selectorKind int

const (
	selectProduction selectorKind = iota + 1
	selectPreview
	selectAllPreviews
)

// Production selects the production environment.
func Production() EnvironmentSelector { return EnvironmentSelector{kind: selectProduction} }

// Preview selects one preview environment by its slug or its id. It never
// selects production, whatever name is given.
func Preview(name string) EnvironmentSelector {
	return EnvironmentSelector{kind: selectPreview, name: name}
}

// AllPreviews selects every environment other than production.
func AllPreviews() EnvironmentSelector { return EnvironmentSelector{kind: selectAllPreviews} }

func (s EnvironmentSelector) selects(label EnvironmentLabel) bool {
	switch s.kind {
	case selectProduction:
		return label.ID == nil
	case selectPreview:
		return label.ID != nil && (*label.ID == s.name || label.Slug == s.name)
	case selectAllPreviews:
		return label.ID != nil
	default:
		return false
	}
}

// WithEnvironments limits the client to the selected environments. A request
// or webhook for any other environment is refused with
// [CodeEnvironmentMismatch], as one outside the secret key's own scope is.
//
// Without this option the client serves every environment its secret key
// serves. The option can only narrow that: it never lets through an
// environment the key does not serve.
//
//	backend.New(backend.WithEnvironments(backend.Production()))
//	backend.New(backend.WithEnvironments(backend.Production(), backend.Preview("pr-41")))
//	backend.New(backend.WithEnvironments(backend.AllPreviews()))
//
// [New] returns an error when no selector is given, or when one is the zero
// value or a [Preview] with an empty name.
func WithEnvironments(selectors ...EnvironmentSelector) Option {
	return func(c *Client) {
		if len(selectors) == 0 {
			c.configErr = newErrorStatus(CodeInvalidConfiguration, http.StatusInternalServerError, "WithEnvironments needs at least one environment")
			return
		}
		for _, selector := range selectors {
			switch {
			case selector.kind == 0:
				c.configErr = newErrorStatus(CodeInvalidConfiguration, http.StatusInternalServerError,
					"WithEnvironments was given an empty selector; use Production, Preview or AllPreviews")
				return
			case selector.kind == selectPreview && selector.name == "":
				c.configErr = newErrorStatus(CodeInvalidConfiguration, http.StatusInternalServerError, "Preview needs the environment's slug or id")
				return
			}
		}
		c.serving = append([]EnvironmentSelector(nil), selectors...)
	}
}

// servesEnvironment reports whether a client limited to the given selectors
// serves the environment. No selectors means no limit.
func servesEnvironment(selectors []EnvironmentSelector, label EnvironmentLabel) bool {
	if len(selectors) == 0 {
		return true
	}
	for _, selector := range selectors {
		if selector.selects(label) {
			return true
		}
	}
	return false
}
