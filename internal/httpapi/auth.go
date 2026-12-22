package httpapi

import (
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/shaunlee/simpleconf/internal/auth"
)

// A route without a key parameter concerns the whole document, which is what
// an empty key means to a Grant.
func canRead(c fiber.Ctx, g *auth.Grant) bool  { return g.CanRead(c.Params("key")) }
func canWrite(c fiber.Ctx, g *auth.Grant) bool { return g.CanWrite(c.Params("key")) }
func canClone(c fiber.Ctx, g *auth.Grant) bool {
	return g.CanClone(c.Params("from_key"), c.Params("to_key"))
}

// protect runs h only for a request whose token allows it. With
// authentication off it is h itself.
func protect(a *auth.Auth, allowed func(fiber.Ctx, *auth.Grant) bool, h fiber.Handler) fiber.Handler {
	if a == nil {
		return h
	}
	return func(c fiber.Ctx) error {
		scheme, token, _ := strings.Cut(c.Get(fiber.HeaderAuthorization), " ")
		var g *auth.Grant
		if strings.EqualFold(scheme, "Bearer") {
			g = a.Lookup(strings.TrimSpace(token))
		}
		if g == nil {
			c.Set(fiber.HeaderWWWAuthenticate, `Bearer realm="simpleconf"`)
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "a valid token is required"})
		}
		if !allowed(c, g) {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "the token does not allow this"})
		}
		return h(c)
	}
}
