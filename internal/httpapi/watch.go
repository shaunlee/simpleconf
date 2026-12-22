package httpapi

import (
	"bufio"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/shaunlee/simpleconf/internal/db"
)

// heartbeatEvery is how often an idle watch sends a comment line. Without
// one, a client that went away would only be noticed at the next change.
var heartbeatEvery = 15 * time.Second

// watch streams the value at a key path as server-sent events: the current
// value at once, then the new one after each change, until done is closed or
// the client goes away.
func watch(done <-chan struct{}) fiber.Handler {
	return func(c fiber.Ctx) error {
		w, err := db.Watch(c.Params("key"))
		if err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
		}
		c.Set("Content-Type", "text/event-stream")
		c.Set("Cache-Control", "no-cache")
		c.Set("X-Accel-Buffering", "no") // or nginx holds events back
		return c.SendStreamWriter(func(bw *bufio.Writer) {
			defer w.Close()
			tick := time.NewTicker(heartbeatEvery)
			defer tick.Stop()
			for {
				select {
				case <-done:
					return
				case <-tick.C:
					bw.WriteString(":\n\n")
				case <-w.C:
					val, changed := w.Value()
					if !changed {
						continue
					}
					writeEvent(bw, val)
				}
				if bw.Flush() != nil {
					return // the client is gone
				}
			}
		})
	}
}

// writeEvent sends one value. A key without a value has an event type of its
// own, so that it cannot be mistaken for one holding null or "".
func writeEvent(bw *bufio.Writer, val string) {
	if val == "" {
		bw.WriteString("event: missing\ndata:\n\n")
		return
	}
	// A document restored from another node keeps that node's line breaks.
	for line := range strings.Lines(val) {
		bw.WriteString("data: ")
		bw.WriteString(strings.TrimRight(line, "\r\n"))
		bw.WriteByte('\n')
	}
	bw.WriteByte('\n')
}
