package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/gopcorn/dashboard/internal/config"
	"github.com/gopcorn/dashboard/internal/fleet"
	"github.com/gopcorn/dashboard/internal/store"
)

// history stores the rates of every kernel: one second samples for an hour, then one minute means.
type history struct {
	st   *store.Store
	cfg  *config.Config
	log  *slog.Logger
	in   chan fleet.Sample
	drop int
}

func newHistory(st *store.Store, cfg *config.Config, log *slog.Logger) *history {
	return &history{st: st, cfg: cfg, log: log, in: make(chan fleet.Sample, 8192)}
}

// add is the sink of the fleet. It never blocks: when the database is slow, samples are dropped.
func (h *history) add(s fleet.Sample) {
	select {
	case h.in <- s:
	default:
		h.drop++
	}
}

func (h *history) run(ctx context.Context) {
	flush := time.NewTicker(5 * time.Second)
	defer flush.Stop()
	maint := time.NewTicker(time.Minute)
	defer maint.Stop()
	var batch []store.Sample
	write := func() {
		if len(batch) == 0 {
			return
		}
		wctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := h.st.AddSamples(wctx, batch); err != nil {
			h.log.Error("history: could not store samples", "err", err, "samples", len(batch))
		}
		batch = batch[:0]
	}
	for {
		select {
		case <-ctx.Done():
			write()
			return
		case s := <-h.in:
			// the in-flight number belongs to the kernel: it comes on a row with no feature
			x := store.Sample{Kernel: s.Kernel, Feature: s.Feature, Res: 1, T: s.T.Truncate(time.Second), Calls: s.Rate.Calls, C4: s.Rate.C4, C5: s.Rate.C5, InFlight: float64(s.InFlight)}
			batch = append(batch, x)
		case <-flush.C:
			write()
			if h.drop > 0 {
				h.log.Warn("history: samples were dropped because the database is slow", "dropped", h.drop)
				h.drop = 0
			}
		case <-maint.C:
			mctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			now := time.Now()
			if err := h.st.RollUp(mctx, now); err != nil {
				h.log.Error("history: roll up", "err", err)
			}
			if err := h.st.Prune(mctx, now, h.cfg.HistoryDays); err != nil {
				h.log.Error("history: prune", "err", err)
			}
			cancel()
		}
	}
}
