package backend_test

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"

	backend "github.com/farther-shore/backend-go"
)

func Example() {
	fs, err := backend.New() // reads FS_SECRET_KEY
	if err != nil {
		log.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.Handle("POST /v1/widgets", fs.Handler(func(fs *backend.Context, w http.ResponseWriter, r *http.Request) error {
		var input struct {
			Name string `json:"name"`
		}
		if err := backend.DecodeJSON(r, &input); err != nil {
			return err
		}
		usage := backend.Usage{Meter: "widgets", Values: map[string]int64{"created": 1}}
		if _, err := fs.Report(r.Context(), usage); err != nil {
			return err
		}
		return json.NewEncoder(w).Encode(map[string]string{"org": fs.Principal.OrgID})
	}, backend.WithPermission("widgets:write")))

	log.Fatal(http.ListenAndServe(":3000", fs.Middleware(mux)))
}

func ExampleFromContext() {
	handler := func(w http.ResponseWriter, r *http.Request) {
		fs, err := backend.RequirePrincipal(backend.FromContext(r.Context()))
		if err != nil {
			backend.WriteError(w, err)
			return
		}
		fmt.Fprintf(w, "hello, %s", fs.Principal.OrgID)
	}
	_ = handler
}

func ExampleContext_MeterStream() {
	stream := func(fs *backend.Context, w http.ResponseWriter, _ *http.Request) error {
		meter := fs.MeterStream()
		for _, token := range []string{"Hello", ", ", "world"} {
			err := meter.Add(backend.Usage{Meter: "model_usage", Values: map[string]int64{"output_tokens": 1}})
			if err != nil {
				return err
			}
			fmt.Fprint(w, token)
			_ = http.NewResponseController(w).Flush()
		}
		// Returning is enough: the middleware reports what was added.
		return nil
	}
	_ = stream
}

func ExamplePermissionSatisfies() {
	granted := []string{"widgets:*", "reports:read"}
	fmt.Println(backend.PermissionSatisfies("widgets:write", granted))
	fmt.Println(backend.PermissionSatisfies("reports:export", granted))
	// Output:
	// true
	// false
}
