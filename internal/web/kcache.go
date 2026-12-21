package web

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
)

// ---------- a short cache of the kernels' GET answers ----------

// kernelCache keeps the answer of each kernel to each GET path for a short time, for all the people who look.
// While the dashboard asks a kernel, the others who need the same answer wait for that ask (single flight).
// So ten people on one page cost one request to each kernel in each TTL.
type kernelCache struct {
	mu sync.Mutex
	m  map[cacheKey]*cacheEntry
}

type cacheKey struct{ kernel, path string }

type cacheEntry struct {
	at   time.Time     // when the last ask ended; zero: never, or forgotten
	val  any           // the decoded answer; nil after an error
	err  error         // why there is no answer
	wait chan struct{} // closed when the running ask ends; nil when no ask runs
}

const (
	// kernelDeadline is how long a page waits for one kernel. A slow kernel must not hold the page.
	kernelDeadline = 4 * time.Second
	// errorTTL is the longest time an error stays in the cache: a kernel that comes back shows soon.
	errorTTL = 5 * time.Second
)

// get returns the answer of the kernel n to path. A fresh answer comes from the cache. Otherwise it asks the
// kernel with ask, or waits for an ask that runs already. The ask does not end when the person goes away: others
// may wait for it. It ends after kernelDeadline.
func (c *kernelCache) get(ctx context.Context, n *fleet.Node, path string, ttl time.Duration, now func() time.Time,
	ask func(context.Context, *fleet.Node) (any, error)) (any, error) {
	key := cacheKey{n.Name, path}
	for {
		c.mu.Lock()
		if c.m == nil {
			c.m = map[cacheKey]*cacheEntry{}
		}
		e := c.m[key]
		if e == nil {
			e = &cacheEntry{}
			c.m[key] = e
		}
		keep := ttl
		if e.err != nil {
			keep = min(ttl, errorTTL)
		}
		if !e.at.IsZero() && now().Sub(e.at) < keep {
			v, err := e.val, e.err
			c.mu.Unlock()
			return v, err
		}
		if w := e.wait; w != nil {
			c.mu.Unlock()
			select {
			case <-w:
				continue // read the answer of that ask
			case <-ctx.Done():
				return nil, errors.New("the page stopped waiting for the kernel")
			}
		}
		w := make(chan struct{})
		e.wait = w
		c.mu.Unlock()

		v, err := c.run(ctx, n, ask)
		c.mu.Lock()
		e.val, e.err, e.at, e.wait = v, err, now(), nil
		close(w)
		c.mu.Unlock()
		return v, err
	}
}

func (c *kernelCache) run(ctx context.Context, n *fleet.Node, ask func(context.Context, *fleet.Node) (any, error)) (v any, err error) {
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), kernelDeadline)
	defer cancel()
	defer func() {
		if p := recover(); p != nil {
			v, err = nil, errors.New("the dashboard could not read the answer of the kernel")
		}
	}()
	v, err = ask(actx, n)
	if err != nil {
		v = nil
		if actx.Err() != nil {
			err = errors.New("the kernel did not answer in " + kernelDeadline.String())
		}
	}
	return v, err
}

// peek returns the last good answer of the kernel to path, of any age, and whether it is still fresh (younger
// than ttl). It never asks the kernel and never waits for an ask.
func (c *kernelCache) peek(kernel, path string, ttl time.Duration, now time.Time) (v any, ok, fresh bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.m[cacheKey{kernel, path}]
	if e == nil || e.val == nil || e.err != nil {
		return nil, false, false
	}
	return e.val, true, !e.at.IsZero() && now.Sub(e.at) < ttl
}

// forget makes the next get of these paths ask the kernel again. A path that ends with "*" forgets every path
// that starts with the part before it.
func (c *kernelCache) forget(kernel string, paths ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, e := range c.m {
		if k.kernel != kernel {
			continue
		}
		for _, p := range paths {
			if pre, ok := strings.CutSuffix(p, "*"); (ok && strings.HasPrefix(k.path, pre)) || k.path == p {
				e.at = time.Time{}
			}
		}
	}
}

// dropAnswers forgets the good answers of a kernel, and keeps its errors. The pages call it for a kernel that the
// stream says is down, so they do not show old answers of a kernel that went away, and still ask it at most once in errorTTL.
func (c *kernelCache) dropAnswers(kernel string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, e := range c.m {
		if k.kernel == kernel && e.err == nil {
			e.at = time.Time{}
		}
	}
}

// cachedGet asks the kernel for GET path through the cache and decodes the answer into a T.
func cachedGet[T any](ctx context.Context, s *Server, kernel, path string, ttl time.Duration) (T, error) {
	var zero T
	n := s.fleet.Node(kernel)
	if n == nil {
		return zero, errors.New("there is no kernel with this name")
	}
	v, err := s.kcache.get(ctx, n, path, ttl, s.now, func(ctx context.Context, n *fleet.Node) (any, error) {
		var x T
		err := n.GetJSON(ctx, path, &x)
		return x, err
	})
	if err != nil {
		return zero, err
	}
	x, _ := v.(T)
	return x, nil
}
