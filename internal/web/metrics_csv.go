package web

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gopcorn/dashboard/internal/store"
)

// ---------- the metrics as CSV: one row for each step of the store ----------

// maxCSVRows is the most rows that one export writes. A larger export gets 413.
var maxCSVRows = 100000 // a variable, so that a test can make it small

// csvHeader is the first row of the export.
var csvHeader = []string{"time_utc", "step_seconds", "kernel", "operation", "calls", "errors_4xx", "errors_5xx", "error_rate",
	"p50_ms", "p95_ms", "p99_ms", "percentile_kind", "mean_ms"}

// errBadParam is the answer for a query parameter that the export cannot use.
type errBadParam string

func (e errBadParam) Error() string { return string(e) }

// csvCell makes a value safe for a spreadsheet: a value that starts with = + - @ (or a tab or a carriage
// return) is a formula there, so it gets a leading apostrophe. Kernel and operation names come from the
// kernels, so the export trusts none of them.
func csvCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// fileSafe makes a name safe for a file name: letters, digits, dot, dash and underscore stay; the rest
// becomes an underscore.
func fileSafe(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" {
		return "_"
	}
	return out
}

// msCell writes seconds as milliseconds with at most 3 decimals.
func msCell(v float64) string { return trimNum(v*1000, 3) }

// csvRow is one row of the export: one point of one operation (or of all operations).
func csvRow(p store.OpPoint, step time.Duration, kernel, op string) []string {
	row := []string{p.T.UTC().Format(time.RFC3339), strconv.Itoa(int(step / time.Second)), csvCell(kernel), csvCell(op),
		strconv.FormatInt(p.Calls, 10), strconv.FormatInt(p.E4, 10), strconv.FormatInt(p.E5, 10), "", "", "", "", "", ""}
	if p.Calls <= 0 {
		return row
	}
	row[7] = trimNum(share(p.E5, p.Calls), 6)
	row[12] = msCell(p.Mean())
	if len(p.Bounds) == 0 {
		return row // the kernel sends no buckets: no percentiles
	}
	kind := "estimate"
	for i, q := range []float64{0.5, 0.95, 0.99} {
		v, over, ok := store.Percentile(p.Buckets, p.Bounds, q)
		if !ok {
			return row
		}
		if over {
			kind = "over_range" // this percentile and the higher ones show the last bucket bound
		}
		row[8+i] = msCell(v)
	}
	row[11] = kind
	return row
}

// metricsCSVRows reads the rows for a query: the scope and the operation of the page, or, with the filters
// of the table and no operation, one series for each operation that the filters keep.
func (s *Server) metricsCSVRows(ctx context.Context, q url.Values) (rows [][]string, kernelName, rangeKey string, err error) {
	rng := parseMetricsRange(q.Get("range"))
	if r := q.Get("range"); r != "" && r != rng.Key {
		return nil, "", "", errBadParam("The range must be 15m, 1h, 6h or 24h.")
	}
	kernels := s.kernelNames()
	kernel := q.Get("kernel")
	switch {
	case kernel == allKernels:
		kernel = ""
	case kernel == "" && len(kernels) > 0:
		kernel = kernels[0]
	case kernel == "":
	case !contains(kernels, kernel):
		return nil, "", "", errNoKernel
	}
	var feature, op string
	if v := q.Get("op"); v != "" {
		f, o, ok := strings.Cut(v, ".")
		if !ok || f == "" || o == "" {
			return nil, "", "", errBadParam("The operation must be feature.op.")
		}
		feature, op = f, o
	}
	kernelName = kernel
	if kernelName == "" {
		kernelName = allKernels
	}
	now := s.now()
	from := now.Add(-rng.D)
	step := store.OpStep(rng.D)
	rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	tf, tq, tc := q.Get("feature"), strings.TrimSpace(q.Get("q")), q.Get("code")
	switch {
	case op != "" || (tf == "" && tq == "" && tc == ""):
		pts, err := s.st.OpSeries(rctx, store.OpFilter{Kernel: kernel, Feature: feature, Op: op}, from, now, step)
		if err != nil {
			return nil, "", "", err
		}
		name := allKernels
		if op != "" {
			name = feature + "." + op
		}
		if len(pts) > maxCSVRows {
			return nil, "", "", errTooMany(len(pts))
		}
		for _, p := range pts {
			rows = append(rows, csvRow(p, step, kernelName, name))
		}
	default:
		// The operations that the table keeps, then their series.
		totals, err := s.st.OpTotals(rctx, store.OpFilter{Kernel: kernel}, from, now)
		if err != nil {
			return nil, "", "", err
		}
		var all []metricsRow
		for _, t := range totals {
			all = append(all, metricsRowOf(t, time.Minute))
		}
		keep := map[string]bool{}
		for _, r := range filterOps(all, tf, tq, tc) {
			keep[r.Name] = true
		}
		if len(keep) == 0 {
			return nil, kernelName, rng.Key, nil
		}
		pts, err := s.st.OpSeriesByOp(rctx, store.OpFilter{Kernel: kernel, Feature: tf}, from, now, step)
		if err != nil {
			return nil, "", "", err
		}
		var kept []store.OpPoint
		for _, p := range pts {
			if keep[p.Feature+"."+p.Op] {
				kept = append(kept, p)
			}
		}
		if len(kept) > maxCSVRows {
			return nil, "", "", errTooMany(len(kept))
		}
		sort.SliceStable(kept, func(i, j int) bool {
			if !kept[i].T.Equal(kept[j].T) {
				return kept[i].T.Before(kept[j].T)
			}
			return opLabel(kept[i].Feature, kept[i].Op) < opLabel(kept[j].Feature, kept[j].Op)
		})
		for _, p := range kept {
			rows = append(rows, csvRow(p, step, kernelName, opLabel(p.Feature, p.Op)))
		}
	}
	return rows, kernelName, rng.Key, nil
}

// errTooMany is the answer for an export over maxCSVRows rows.
type errTooMany int

func (e errTooMany) Error() string {
	return fmt.Sprintf("The export has %d rows. The limit is %d. Choose a shorter range, one kernel or one operation.", int(e), maxCSVRows)
}

// metricsCSV sends the metrics of the page as CSV (RFC 4180, UTF-8, a header row), as a download.
func (s *Server) metricsCSV(c *Ctx) {
	rows, kernel, rng, err := s.metricsCSVRows(c.R.Context(), c.R.URL.Query())
	var bad errBadParam
	var many errTooMany
	switch {
	case errors.Is(err, errNoKernel):
		http.Error(c.W, "There is no kernel with this name.", http.StatusNotFound)
		return
	case errors.As(err, &bad):
		http.Error(c.W, bad.Error(), http.StatusBadRequest)
		return
	case errors.As(err, &many):
		http.Error(c.W, many.Error(), http.StatusRequestEntityTooLarge)
		return
	case err != nil:
		s.log.Error("metrics csv", "err", err)
		http.Error(c.W, "Could not read the metrics.", http.StatusInternalServerError)
		return
	}
	name := fmt.Sprintf("metrics-%s-%s-%s.csv", fileSafe(kernel), rng, s.now().UTC().Format("2006-01-02"))
	h := c.W.Header()
	h.Set("Content-Type", "text/csv; charset=utf-8")
	h.Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w := csv.NewWriter(c.W)
	w.UseCRLF = true // RFC 4180
	_ = w.Write(csvHeader)
	for _, r := range rows {
		if err := w.Write(r); err != nil {
			return // the browser went away
		}
	}
	w.Flush()
}
