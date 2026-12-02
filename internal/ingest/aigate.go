package ingest

import (
	"context"
	"slices"
	"sync"
)

// aiGate lets one AI request through at a time. Ollama works on one request
// after the other anyway; waiting here instead means the time spent waiting
// doesn't count against the request's timeout, and someone pressing "Fill
// in with AI" goes ahead of documents being imported in the background.
type aiGate struct {
	mu             sync.Mutex
	held           bool
	urgent, normal []chan struct{}
}

func (g *aiGate) acquire(ctx context.Context, urgent bool) error {
	g.mu.Lock()
	if !g.held {
		g.held = true
		g.mu.Unlock()
		return nil
	}
	ch := make(chan struct{})
	if urgent {
		g.urgent = append(g.urgent, ch)
	} else {
		g.normal = append(g.normal, ch)
	}
	g.mu.Unlock()

	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		g.mu.Lock()
		waiting := slices.Contains(g.urgent, ch) || slices.Contains(g.normal, ch)
		g.urgent = slices.DeleteFunc(g.urgent, func(c chan struct{}) bool { return c == ch })
		g.normal = slices.DeleteFunc(g.normal, func(c chan struct{}) bool { return c == ch })
		g.mu.Unlock()
		if !waiting {
			// It was handed to us just now; pass it on.
			g.release()
		}
		return ctx.Err()
	}
}

func (g *aiGate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	var next chan struct{}
	switch {
	case len(g.urgent) > 0:
		next, g.urgent = g.urgent[0], g.urgent[1:]
	case len(g.normal) > 0:
		next, g.normal = g.normal[0], g.normal[1:]
	default:
		g.held = false
		return
	}
	close(next) // stays held, now by the waiter
}
