package backend

import (
	"net/http"
	"strings"
)

// The gateway has already enforced a route's required permission before the
// request reaches the backend. These helpers are for finer checks inside a
// handler, such as field-level or record-level rules.
//
// Checks on a [Context] fail closed: a request with no permission set holds
// no permission, whether or not it carries a caller.

const wildcard = "*"

// PermissionSatisfies reports whether the granted permissions satisfy the
// required one: by the global "*" grant, by the exact key, or by
// "<subject>:*". A required "<subject>:*" is satisfied by any grant on that
// subject. Malformed requirements are denied and malformed grants are ignored.
//
// This is the pure rule. Use [HasPermission] to check a request: it also
// denies a request that has no permission set at all.
func PermissionSatisfies(required string, granted []string) bool {
	subject, verb, valid := permissionParts(required)
	if required != wildcard && !valid {
		return false
	}
	for _, grant := range granted {
		if grant == wildcard {
			return true
		}
		grantSubject, grantVerb, grantValid := permissionParts(grant)
		if grantValid && valid && grantSubject == subject &&
			(verb == wildcard || grantVerb == wildcard || grantVerb == verb) {
			return true
		}
	}
	return false
}

// permissionParts reads the first colon as the subject/verb separator.
func permissionParts(token string) (subject, verb string, valid bool) {
	subject, verb, found := strings.Cut(token, ":")
	return subject, verb, found && subject != "" && subject != wildcard && verb != ""
}

// RoutePermission returns the conventional permission for a subject and an
// HTTP method: "<subject>:read" for GET, HEAD and OPTIONS, and
// "<subject>:write" for everything else.
func RoutePermission(subject, method string) string {
	switch strings.ToUpper(method) {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return subject + ":read"
	default:
		return subject + ":write"
	}
}

// HasPermission reports whether the caller of a verified request holds a
// permission. A nil context, or one with no permission set, holds none.
func HasPermission(ctx *Context, key string) bool {
	if ctx == nil || ctx.Permissions == nil {
		return false
	}
	if PermissionSatisfies(key, ctx.Permissions) {
		return true
	}
	return PermissionSatisfies(key, ctx.UnassignedProductPermissions)
}

// RequirePermission returns a permission_denied [*Error] (403) unless the
// caller holds the permission.
func RequirePermission(ctx *Context, key string) error {
	if HasPermission(ctx, key) {
		return nil
	}
	refused := newError(ErrorCodePermissionDenied, "missing required permission: %s", key)
	refused.RequiredPermission = key
	return refused
}

// RequireOption configures [RequirePrincipal].
type RequireOption func(*requireOptions)

type requireOptions struct{ permission string }

// WithPermission makes [RequirePrincipal] also require a permission, such as
// "widgets:write".
func WithPermission(key string) RequireOption {
	return func(o *requireOptions) { o.permission = key }
}

// RequirePrincipal asserts that a request was verified and carries a caller,
// and returns the context. After it succeeds, ctx.Principal is non-nil.
//
// It returns an [*Error] the middleware and [WriteError] turn into a
// response: 401 context_unverified when ctx is nil (the middleware is not
// mounted before the handler), 401 principal_required when the request is
// verified but has no caller, and 403 permission_denied when the caller lacks
// a permission passed with [WithPermission].
func RequirePrincipal(ctx *Context, options ...RequireOption) (*Context, error) {
	var opts requireOptions
	for _, option := range options {
		option(&opts)
	}
	if ctx == nil {
		return nil, newError(ErrorCodeContextUnverified,
			"no verified context on this request: the verifying middleware is not mounted before this handler")
	}
	if ctx.Principal == nil {
		return nil, newError(ErrorCodePrincipalRequired,
			"the request is verified but carries no caller identity")
	}
	if ctx.SignedContext == nil {
		return nil, newError(ErrorCodeContextUnverified,
			"the request carries a principal without its signed source claims")
	}
	if opts.permission != "" {
		if err := RequirePermission(ctx, opts.permission); err != nil {
			return nil, err
		}
	}
	return ctx, nil
}

// RequireMember asserts that the caller is a member (a person signed in or
// using a personal API key) and returns the subject. It returns a
// member_subject_required [*Error] (403) for a service account or a request
// with no caller.
func RequireMember(ctx *Context) (Subject, error) {
	if ctx == nil || ctx.Principal == nil || ctx.Principal.Subject.Kind != SubjectKindMember {
		return Subject{}, newError(ErrorCodeMemberSubjectRequired,
			"this operation requires a member subject (a user session or a personal key)")
	}
	return ctx.Principal.Subject, nil
}

// RequireService asserts that the caller is a service account and returns the
// subject. It returns a service_subject_required [*Error] (403) for a member
// or a request with no caller.
func RequireService(ctx *Context) (Subject, error) {
	if ctx == nil || ctx.Principal == nil || ctx.Principal.Subject.Kind != SubjectKindService {
		return Subject{}, newError(ErrorCodeServiceSubjectRequired,
			"this operation requires a service subject (an org-owned service-account key)")
	}
	return ctx.Principal.Subject, nil
}

// IsPortalSession reports whether the caller is a member signed in to the
// business's site, as opposed to using an API key. It is false when the
// request carried no caller; use [Context.CredentialKind] to tell those
// apart.
func IsPortalSession(ctx *Context) bool {
	kind, ok := ctx.CredentialKind()
	return ok && kind == CredentialKindPortalSession
}

// CredentialKind returns the credential the caller authenticated with:
// [CredentialKindPortalSession] for a member signed in to the business's
// site, and [CredentialKindAPIKey] for a personal key or any service account
// key. ok is false when the request carried no caller.
func (c *Context) CredentialKind() (kind CredentialKind, ok bool) {
	if c == nil || c.Principal == nil {
		return "", false
	}
	subject := c.Principal.Subject
	if subject.Kind == SubjectKindMember && subject.Via == MemberViaSession {
		return CredentialKindPortalSession, true
	}
	return CredentialKindAPIKey, true
}
