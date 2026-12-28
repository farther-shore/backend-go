// Package backend is the Farther Shore backend SDK for Go.
//
// Farther Shore's gateway authenticates a business's customers, enforces
// their plans and forwards each request to the business's backend with a
// signature. This package runs in that backend. It verifies that a request
// came through the gateway, says who the caller is, and reports what the
// request used.
//
// Create one [Client] with [New] and wrap the router with
// [Client.Middleware]. Handlers read the verified request with
// [FromContext], or are wrapped with [Client.Handler] to receive it
// directly. [Context.Report] records usage, and [Context.Track] records an
// analytics event, which is never billed.
//
// Verification cannot be turned off. A request that did not come through the
// gateway never reaches a handler.
//
// The package depends only on the standard library. Adapters for Gin and
// Fiber are separate modules: github.com/farther-shore/backend-go/gin and
// github.com/farther-shore/backend-go/fiber. Package backendtest helps test a
// backend without a network.
//
// This is not a client for the Farther Shore management API.
package backend
