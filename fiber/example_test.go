package backendfiber_test

import (
	backend "github.com/farther-shore/backend-go"
	backendfiber "github.com/farther-shore/backend-go/fiber"
	"github.com/gofiber/fiber/v3"
)

// The README's Fiber example, compiled.
func newApp(fs *backend.Client) *fiber.App {
	app := fiber.New()
	app.Use(backendfiber.Middleware(fs))
	app.Post("/v1/widgets", backendfiber.Require(backend.WithPermission("widgets:write")), func(c fiber.Ctx) error {
		fsc := backendfiber.FromContext(c)
		usage := backend.Usage{Meter: "widgets", Values: map[string]int64{"created": 1}}
		if _, err := fsc.Report(c.Context(), usage); err != nil {
			return err
		}
		return c.JSON(fiber.Map{"org": fsc.Principal.OrgID})
	})
	return app
}

func ExampleMiddleware() {
	fs, err := backend.New() // reads the secret key from FS_SECRET_KEY
	if err != nil {
		panic(err)
	}
	_ = newApp(fs)
}
