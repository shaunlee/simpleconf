package db

import (
	"fmt"
	"strings"
	"testing"
)

// BenchmarkScale measures the operations whose cost can grow with the size of
// the object they touch, or of the document around it. Every case starts from
// a document of its own.
func BenchmarkScale(b *testing.B) {
	entry := map[string]any{"name": strings.Repeat("x", 40), "port": 8000}
	for _, n := range []int{10, 100, 1000, 10000} {
		run := func(name string, f func(b *testing.B)) {
			b.Run(fmt.Sprintf("%s/%dkeys", name, n), func(b *testing.B) {
				resetConfig()
				defer resetConfig()
				list := make([]any, n)
				for i := range n {
					setonly(fmt.Sprintf("app.svc%05d", i), entry)
					list[i] = entry
				}
				setonly("list", list)
				b.ReportAllocs()
				b.ResetTimer()
				f(b)
			})
		}
		run("Get_object", func(b *testing.B) {
			for b.Loop() {
				Get("app")
			}
		})
		run("Get_array", func(b *testing.B) {
			for b.Loop() {
				Get("list")
			}
		})
		run("Set_then_get_object", func(b *testing.B) {
			for b.Loop() {
				setonly("app.svc00000.port", 1)
				Get("app")
			}
		})
		run("Set_then_get_whole", func(b *testing.B) {
			for b.Loop() {
				setonly("app.svc00000.port", 1)
				Get("")
			}
		})
		// Deletes the oldest key and adds it back at the end.
		run("Del_oldest", func(b *testing.B) {
			keys := make([]string, n)
			for i := range keys {
				keys[i] = fmt.Sprintf("app.svc%05d", i)
			}
			i := 0
			for b.Loop() {
				delonly(keys[i%n])
				setonly(keys[i%n], 1)
				i++
			}
		})
		// One write seen by 1000 watchers of the object around it.
		run("Watch_1000", func(b *testing.B) {
			ws := make([]*Watcher, 1000)
			for i := range ws {
				w, err := Watch("app")
				if err != nil {
					b.Fatal(err)
				}
				defer w.Close()
				ws[i] = w
			}
			i := 0
			for b.Loop() {
				setonly("app.svc00000.port", i)
				for _, w := range ws {
					w.Value()
				}
				i++
			}
		})
	}
}

func BenchmarkGetParallel(b *testing.B) {
	resetConfig()
	setonly("bench", "mark")
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			Get("bench")
		}
	})
}
