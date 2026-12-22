package httpapi

import (
	"sync"

	"github.com/goccy/go-json"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/shaunlee/simpleconf/internal/auth"
	"github.com/shaunlee/simpleconf/internal/cluster"
)

const version = "v0.10.0"

// New builds the client API. With a nil a every request is allowed.
func New(a *auth.Auth) *fiber.App {
	app := fiber.New(fiber.Config{
		JSONEncoder: json.Marshal,
		JSONDecoder: json.Unmarshal,
	})
	app.Use(recover.New())

	// Watches never end by themselves, and Shutdown waits for every request.
	done := make(chan struct{})
	var once sync.Once
	app.Hooks().OnPreShutdown(func() error {
		once.Do(func() { close(done) })
		return nil
	})

	// Open to all, for health checks.
	app.Get("/", func(c fiber.Ctx) error {
		return c.JSON(fiber.Map{
			"role":    cluster.Role(),
			"version": version,
		})
	})

	// Whether reads are answered yet, for a load balancer or an orchestrator.
	app.Get("/ready", whenReady(func(c fiber.Ctx) error {
		return c.JSON(fiber.Map{"ready": true})
	}))

	app.Get("/db", protect(a, canRead, whenReady(whole)))
	app.Get("/db/:key", protect(a, canRead, whenReady(single)))
	app.Put("/db/:key", protect(a, canWrite, update))
	app.Delete("/db/:key", protect(a, canWrite, forget))
	app.Post("/clone/:from_key/:to_key", protect(a, canClone, clone))
	app.Post("/vacuum", protect(a, canWrite, vacuum))
	app.Get("/watch", protect(a, canRead, whenReady(watch(done))))
	app.Get("/watch/:key", protect(a, canRead, whenReady(watch(done))))

	return app
}
