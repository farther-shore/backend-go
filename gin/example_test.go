package backendgin_test

import (
	"net/http"

	backend "github.com/farther-shore/backend-go"
	backendgin "github.com/farther-shore/backend-go/gin"
	"github.com/gin-gonic/gin"
)

// The README's Gin example, compiled.
func newRouter(fs *backend.Client) *gin.Engine {
	router := gin.New()
	router.Use(backendgin.Middleware(fs))
	router.POST("/v1/widgets", backendgin.Require(backend.WithPermission("widgets:write")), func(c *gin.Context) {
		fsc := backendgin.FromContext(c)
		usage := backend.Usage{Meter: "widgets", Values: map[string]int64{"created": 1}}
		if _, err := fsc.Report(c.Request.Context(), usage); err != nil {
			backendgin.Abort(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"org": fsc.Principal.OrgID})
	})
	return router
}

func ExampleMiddleware() {
	fs, err := backend.New() // reads the secret key from FS_SECRET_KEY
	if err != nil {
		panic(err)
	}
	_ = newRouter(fs)
}
