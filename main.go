// seccalc - SEC Large Trader notional calculator (stocks/ETFs; no options)
//
// DISCLAIMER
// This tool is for informational purposes only and is not legal, tax, or investment advice.
// Always consult qualified professionals and verify results against your broker statements.
//
// Purpose
// Reads one or more Schwab “Order Status” CSV exports, aggregates executed activity by
// calendar day in Eastern Time (ET), and produces an output CSV for Large Trader threshold checks:
//   - $20,000,000 notional in any single day
//   - $200,000,000 cumulative across the provided files
//
// Notional per executed row (no netting):
//   notional = abs(quantity) * fill_price
//
// Executed activity rules:
//   - Include Status exactly "Filled" or "Closed partial fill" (case-insensitive).
//   - For "Closed partial fill", include ONLY if:
//       (a) parsed quantity != 0
//       (b) parsed Fill Price is present and > 0
//     If invalid, skip the row and (in --verbose) log a warning.
//
// Date bucketing:
//   - Uses the date from "Time and Date(ET)" (layout: "3:04 PM 01/02/2006").
//   - Buckets by calendar day in ET; outputs YYYY-MM-DD.
//
// Dedupe safeguard (ON by default):
//   - Primary dedupe key: Order Number (string).
//   - If Order Number missing, key = Symbol + Status + Action + Quantity + FillPrice + TimeAndDate.
//   - Disable with --no-dedupe.
//
// Output CSV (default sec.csv):
//   date,day_dollar_value,day_share_volume,day_executed_rows,triggers_20m,
//   running_cumulative_dollar_value,running_triggers_200m
//
// TOTAL row:
//   - date = "TOTAL"
//   - day_dollar_value = cumulative across all days
//   - day_share_volume = cumulative share volume
//   - day_executed_rows = total executed rows included
//   - triggers_20m = true if ANY day met $20M
//   - running_* columns reflect final cumulative and $200M trigger
//
// Build & run:
//   go mod tidy
//   go build -o seccalc .
//   ./seccalc --verbose file1.csv file2.csv
//
// Flags:
//   --out <path>      output CSV path (default "sec.csv")
//   --no-dedupe       disable dedupe safeguard
//   --strict          fail on bad rows / missing required columns
//   --verbose         log warnings to stderr
package main

import (
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "time/tzdata" // embed IANA tzdata so America/New_York works even in minimal containers

	"github.com/shopspring/decimal"
)

type Config struct {
	OutPath  string
	Dedupe   bool
	Strict   bool
	Verbose  bool
}

type DayTotals struct {
	Dollar decimal.Decimal
	Shares int64
	Rows   int64
}

type Stats struct {
	FilesProvided      int
	FilesProcessed     int
	FilesSkipped       int

	TotalRowsRead      int64
	ExecutedStatusRows int64 // status matched Filled/Closed partial fill (even if later invalid)
	ExecutedRowsCounted int64 // rows actually included after validation + dedupe
	DedupeDuplicates   int64

	MinDate string // YYYY-MM-DD (included rows only)
	MaxDate string // YYYY-MM-DD (included rows only)

	MaxSingleDayNotional decimal.Decimal
	AnyDayTrigger20M      bool
	TotalTrigger200M      bool
}

type WarnLogger struct{ Verbose bool }

func (w WarnLogger) Warnf(format string, args ...any) {
	if !w.Verbose {
		return
	}
	// Keep it concise; stderr only.
	fmt.Fprintf(os.Stderr, "WARN: "+format+"\n", args...)
}

var (
	// Robust extractors:
	// Quantity examples: "5,000 Shares", "400 Shares", "-1,000 Shares"
	reFirstInt = regexp.MustCompile(`[-+]?\d[\d,]*`)

	// Price examples: "$82.8805", "82.88", "Limit $38,750.00"
	reFirstNum = regexp.MustCompile(`[-+]?\d+(?:\.\d+)?`)

	errSkipFile = errors.New("skip file")
)

type SkipFileError struct {
	File   string
	Reason string
}

func (e SkipFileError) Error() string {
	return fmt.Sprintf("skipping %s: %s", e.File, e.Reason)
}
func (e SkipFileError) Unwrap() error { return errSkipFile }

func normalizeHeader(s string) string {
	s = strings.TrimSpace(s)
	// Strip UTF-8 BOM if present.
	s = strings.TrimPrefix(s, "\ufeff")
	return strings.ToLower(s)
}

func parseQuantity(field string) (int64, error) {
	raw := strings.TrimSpace(field)
	if raw == "" || raw == "-" {
		return 0, fmt.Errorf("missing quantity")
	}
	m := reFirstInt.FindString(raw)
	if m == "" {
		return 0, fmt.Errorf("no integer quantity found in %q", raw)
	}
	m = strings.ReplaceAll(m, ",", "")
	qty, err := strconv.ParseInt(m, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid quantity %q: %w", m, err)
	}
	return qty, nil
}

func parsePrice(field string) (decimal.Decimal, error) {
	raw := strings.TrimSpace(field)
	if raw == "" || raw == "-" {
		return decimal.Decimal{}, fmt.Errorf("missing fill price")
	}

	// Remove common adornments before numeric extraction.
	raw = strings.ReplaceAll(raw, "$", "")
	raw = strings.ReplaceAll(raw, ",", "")
	raw = strings.TrimSpace(raw)

	m := reFirstNum.FindString(raw)
	if m == "" {
		return decimal.Decimal{}, fmt.Errorf("no numeric price found in %q", field)
	}

	d, err := decimal.NewFromString(m)
	if err != nil {
		return decimal.Decimal{}, fmt.Errorf("invalid price %q: %w", m, err)
	}
	return d, nil
}

func parseTimeET(field string, etLoc *time.Location) (time.Time, error) {
	raw := strings.TrimSpace(field)
	if raw == "" || raw == "-" {
		return time.Time{}, fmt.Errorf("missing time and date(et)")
	}
	// Schwab export example: "12:12 PM 01/15/2026"
	const layout = "3:04 PM 01/02/2006"
	t, err := time.ParseInLocation(layout, raw, etLoc)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid time %q (expected %q): %w", raw, layout, err)
	}
	return t, nil
}

func absInt64(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}

func statusNorm(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}
func actionNorm(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func makeDedupeKey(orderNumber string, symbol string, status string, action string, absQty int64, fillPrice decimal.Decimal, t time.Time) string {
	on := strings.TrimSpace(orderNumber)
	if on != "" {
		return "ON:" + on
	}
	// Fallback: stable, canonical composite. (No spaces; normalized strings.)
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	return fmt.Sprintf("FB:%s|%s|%s|%d|%s|%s",
		sym,
		statusNorm(status),
		actionNorm(action),
		absQty,
		fillPrice.String(),
		t.Format(time.RFC3339),
	)
}

type columnIndex struct {
	Symbol     int
	Status     int
	Action     int
	Quantity   int
	FillPrice  int
	TimeAndDate int
	OrderNumber int // optional; -1 if absent
}

func requireColumns(header []string) (columnIndex, []string, map[string]int) {
	hmap := make(map[string]int, len(header))
	for i, col := range header {
		hmap[normalizeHeader(col)] = i
	}

	get := func(name string) int {
		if idx, ok := hmap[name]; ok {
			return idx
		}
		return -1
	}

	ci := columnIndex{
		Symbol:      get("symbol"),
		Status:      get("status"),
		Action:      get("action"),
		Quantity:    get("quantity|face value"),
		FillPrice:   get("fill price"),
		TimeAndDate: get("time and date(et)"),
		OrderNumber: get("order number"),
	}

	var missing []string
	if ci.Symbol < 0 {
		missing = append(missing, "Symbol")
	}
	if ci.Status < 0 {
		missing = append(missing, "Status")
	}
	if ci.Action < 0 {
		missing = append(missing, "Action")
	}
	if ci.Quantity < 0 {
		missing = append(missing, "Quantity|Face Value")
	}
	if ci.FillPrice < 0 {
		missing = append(missing, "Fill Price")
	}
	if ci.TimeAndDate < 0 {
		missing = append(missing, "Time and Date(ET)")
	}

	return ci, missing, hmap
}

func processCSVReader(
	r *csv.Reader,
	filename string,
	cfg Config,
	etLoc *time.Location,
	agg map[string]*DayTotals,
	seen map[string]struct{},
	stats *Stats,
	warn WarnLogger,
) error {
	// Be tolerant of variable record widths.
	r.FieldsPerRecord = -1
	r.TrimLeadingSpace = true

	header, err := r.Read()
	if err != nil {
		return fmt.Errorf("%s: read header: %w", filename, err)
	}

	ci, missing, _ := requireColumns(header)
	if len(missing) > 0 {
		if cfg.Strict {
			return fmt.Errorf("%s: missing required columns: %s", filename, strings.Join(missing, ", "))
		}
		return SkipFileError{
			File:   filename,
			Reason: fmt.Sprintf("missing required columns: %s", strings.Join(missing, ", ")),
		}
	}

	// Determine max required index to quickly detect short rows.
	maxIdx := ci.Symbol
	for _, v := range []int{ci.Status, ci.Action, ci.Quantity, ci.FillPrice, ci.TimeAndDate} {
		if v > maxIdx {
			maxIdx = v
		}
	}
	// OrderNumber is optional and not part of the required max.

	var line int = 1 // header is line 1
	for {
		record, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			// A CSV parse error is not safely recoverable mid-file.
			return fmt.Errorf("%s: CSV parse error near line %d: %w", filename, line+1, err)
		}
		line++
		stats.TotalRowsRead++

		if len(record) <= maxIdx {
			msg := fmt.Sprintf("%s: line %d: short row (got %d fields; need at least %d)", filename, line, len(record), maxIdx+1)
			if cfg.Strict {
				return errors.New(msg)
			}
			warn.Warnf("%s; skipping row", msg)
			continue
		}

		status := strings.TrimSpace(record[ci.Status])
		sn := statusNorm(status)
		isFilled := sn == "filled"
		isClosedPartial := sn == "closed partial fill"
		if !isFilled && !isClosedPartial {
			continue
		}
		stats.ExecutedStatusRows++

		symbol := strings.TrimSpace(record[ci.Symbol])
		action := strings.TrimSpace(record[ci.Action])

		qty, qerr := parseQuantity(record[ci.Quantity])
		price, perr := parsePrice(record[ci.FillPrice])
		t, terr := parseTimeET(record[ci.TimeAndDate], etLoc)

		// Closed partial fill special rule:
		if isClosedPartial {
			// Count it ONLY if both qty != 0 and fill price present and > 0.
			// If missing/invalid: skip (warn only in --verbose).
			if qerr != nil || perr != nil || terr != nil || qty == 0 || price.Cmp(decimal.NewFromInt(0)) <= 0 {
				warn.Warnf("%s: line %d: skipping Closed partial fill due to invalid qty/price/time (qty=%q, fillPrice=%q, time=%q)",
					filename, line, record[ci.Quantity], record[ci.FillPrice], record[ci.TimeAndDate])
				continue
			}
		} else {
			// Filled rows: treat parse failures as fatal in strict, else skip.
			if qerr != nil || perr != nil || terr != nil {
				msg := fmt.Sprintf("%s: line %d: invalid Filled row: qtyErr=%v priceErr=%v timeErr=%v",
					filename, line, qerr, perr, terr)
				if cfg.Strict {
					return errors.New(msg)
				}
				warn.Warnf("%s; skipping row", msg)
				continue
			}
			// Also reject zero/negative price or zero quantity.
			if qty == 0 || price.Cmp(decimal.NewFromInt(0)) <= 0 {
				msg := fmt.Sprintf("%s: line %d: invalid Filled row values (qty=%d, price=%s)", filename, line, qty, price.String())
				if cfg.Strict {
					return errors.New(msg)
				}
				warn.Warnf("%s; skipping row", msg)
				continue
			}
		}

		absQty := absInt64(qty)
		notional := decimal.NewFromInt(absQty).Mul(price)

		day := t.In(etLoc).Format("2006-01-02")

		// Dedupe
		if cfg.Dedupe {
			var on string
			if ci.OrderNumber >= 0 && ci.OrderNumber < len(record) {
				on = record[ci.OrderNumber]
			}
			key := makeDedupeKey(on, symbol, status, action, absQty, price, t)
			if _, ok := seen[key]; ok {
				stats.DedupeDuplicates++
				continue
			}
			seen[key] = struct{}{}
		}

		dt := agg[day]
		if dt == nil {
			dt = &DayTotals{Dollar: decimal.NewFromInt(0)}
			agg[day] = dt
		}
		dt.Dollar = dt.Dollar.Add(notional)
		dt.Shares += absQty
		dt.Rows++

		stats.ExecutedRowsCounted++

		// Track date range on included rows.
		if stats.MinDate == "" || day < stats.MinDate {
			stats.MinDate = day
		}
		if stats.MaxDate == "" || day > stats.MaxDate {
			stats.MaxDate = day
		}
	}

	return nil
}

func processFile(
	path string,
	cfg Config,
	etLoc *time.Location,
	agg map[string]*DayTotals,
	seen map[string]struct{},
	stats *Stats,
	warn WarnLogger,
) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	r := csv.NewReader(f)
	if err := processCSVReader(r, path, cfg, etLoc, agg, seen, stats, warn); err != nil {
		return err
	}

	return nil
}

func writeOutputCSV(outPath string, agg map[string]*DayTotals, warn WarnLogger) (totalDollar decimal.Decimal, totalShares int64, totalRows int64, anyDay20M bool, maxDay decimal.Decimal, err error) {
	// Ensure output directory exists.
	dir := filepath.Dir(outPath)
	if dir != "." && dir != "" {
		if mkErr := os.MkdirAll(dir, 0o755); mkErr != nil {
			return decimal.Decimal{}, 0, 0, false, decimal.Decimal{}, fmt.Errorf("create output dir %s: %w", dir, mkErr)
		}
	}

	dates := make([]string, 0, len(agg))
	for d := range agg {
		dates = append(dates, d)
	}
	sort.Strings(dates)

	f, err := os.Create(outPath)
	if err != nil {
		return decimal.Decimal{}, 0, 0, false, decimal.Decimal{}, fmt.Errorf("create output %s: %w", outPath, err)
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close output %s: %w", outPath, cerr)
		}
	}()

	w := csv.NewWriter(f)
	defer w.Flush()

	header := []string{
		"date",
		"day_dollar_value",
		"day_share_volume",
		"day_executed_rows",
		"triggers_20m",
		"running_cumulative_dollar_value",
		"running_triggers_200m",
	}
	if err := w.Write(header); err != nil {
		return decimal.Decimal{}, 0, 0, false, decimal.Decimal{}, fmt.Errorf("write header: %w", err)
	}

	thr20 := decimal.NewFromInt(20000000)
	thr200 := decimal.NewFromInt(200000000)

	running := decimal.NewFromInt(0)

	for _, d := range dates {
		dt := agg[d]
		if dt == nil {
			continue
		}

		if dt.Dollar.Cmp(maxDay) > 0 {
			maxDay = dt.Dollar
		}

		trig20 := dt.Dollar.Cmp(thr20) >= 0
		if trig20 {
			anyDay20M = true
		}

		running = running.Add(dt.Dollar)
		runningTrig200 := running.Cmp(thr200) >= 0

		totalShares += dt.Shares
		totalRows += dt.Rows

		row := []string{
			d,
			dt.Dollar.StringFixed(2),
			strconv.FormatInt(dt.Shares, 10),
			strconv.FormatInt(dt.Rows, 10),
			strconv.FormatBool(trig20),
			running.StringFixed(2),
			strconv.FormatBool(runningTrig200),
		}
		if err := w.Write(row); err != nil {
			return decimal.Decimal{}, 0, 0, false, decimal.Decimal{}, fmt.Errorf("write row for %s: %w", d, err)
		}
	}

	// TOTAL row (even if no dates)
	totalDollar = running
	totalTrig200 := totalDollar.Cmp(thr200) >= 0

	totalRow := []string{
		"TOTAL",
		totalDollar.StringFixed(2),
		strconv.FormatInt(totalShares, 10),
		strconv.FormatInt(totalRows, 10),
		// For TOTAL row: triggers_20m = true if ANY day hit $20M (documented in header comment).
		strconv.FormatBool(anyDay20M),
		totalDollar.StringFixed(2),
		strconv.FormatBool(totalTrig200),
	}
	if err := w.Write(totalRow); err != nil {
		return decimal.Decimal{}, 0, 0, false, decimal.Decimal{}, fmt.Errorf("write TOTAL row: %w", err)
	}

	w.Flush()
	if err := w.Error(); err != nil {
		return decimal.Decimal{}, 0, 0, false, decimal.Decimal{}, fmt.Errorf("flush output: %w", err)
	}

	_ = warn // reserved for future output-related warnings
	return totalDollar, totalShares, totalRows, anyDay20M, maxDay, nil
}

func main() {
	var cfg Config
	var noDedupe bool

	flag.StringVar(&cfg.OutPath, "out", "sec.csv", "output CSV path (default sec.csv)")
	flag.BoolVar(&noDedupe, "no-dedupe", false, "disable dedupe safeguard (debugging)")
	flag.BoolVar(&cfg.Strict, "strict", false, "fail on bad rows / missing required columns")
	flag.BoolVar(&cfg.Verbose, "verbose", false, "log warnings to stderr")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage:\n  %s [--out sec.csv] [--no-dedupe] [--strict] [--verbose] file1.csv file2.csv ...\n\n", filepath.Base(os.Args[0]))
		fmt.Fprintf(os.Stderr, "Reads Schwab Order Status CSV exports and writes daily SEC Large Trader totals.\n\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	cfg.Dedupe = !noDedupe
	files := flag.Args()
	if len(files) == 0 {
		flag.Usage()
		os.Exit(2)
	}

	warn := WarnLogger{Verbose: cfg.Verbose}

	etLoc, err := time.LoadLocation("America/New_York")
	if err != nil {
		// With time/tzdata imported, this should be rare.
		fmt.Fprintf(os.Stderr, "ERROR: unable to load America/New_York timezone: %v\n", err)
		os.Exit(1)
	}

	stats := &Stats{MaxSingleDayNotional: decimal.NewFromInt(0)}
	stats.FilesProvided = len(files)

	agg := make(map[string]*DayTotals)

	var seen map[string]struct{}
	if cfg.Dedupe {
		seen = make(map[string]struct{}, 1024)
	}

	for _, path := range files {
		err := processFile(path, cfg, etLoc, agg, seen, stats, warn)
		if err != nil {
			if errors.Is(err, errSkipFile) {
				stats.FilesSkipped++
				warn.Warnf("%v", err)
				continue
			}
			fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
			os.Exit(1)
		}
		stats.FilesProcessed++
	}

	totalDollar, totalShares, totalRows, anyDay20M, maxDay, err := writeOutputCSV(cfg.OutPath, agg, warn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		os.Exit(1)
	}

	stats.MaxSingleDayNotional = maxDay
	stats.AnyDayTrigger20M = anyDay20M
	stats.TotalTrigger200M = totalDollar.Cmp(decimal.NewFromInt(200000000)) >= 0

	if cfg.Dedupe {
		statsUnique := int64(len(seen))
		// "unique orders after dedupe" is the number of unique dedupe keys for included rows.
		// It should equal ExecutedRowsCounted unless duplicates were present.
		_ = statsUnique
	}

	// Summary (stdout)
	var uniqueOrders int64
	if cfg.Dedupe {
		uniqueOrders = int64(len(seen))
	} else {
		uniqueOrders = stats.ExecutedRowsCounted
	}

	dateRange := "N/A"
	if stats.MinDate != "" && stats.MaxDate != "" {
		dateRange = fmt.Sprintf("%s .. %s", stats.MinDate, stats.MaxDate)
	}

	fmt.Printf(
		"seccalc summary\n"+
			"  files_provided: %d\n"+
			"  files_processed: %d\n"+
			"  files_skipped: %d\n"+
			"  dedupe: %v\n"+
			"  total_rows_read: %d\n"+
			"  executed_status_rows: %d\n"+
			"  executed_rows_counted: %d\n"+
			"  unique_orders_after_dedupe: %d\n"+
			"  dedupe_duplicates_skipped: %d\n"+
			"  date_range_et: %s\n"+
			"  max_single_day_notional: %s\n"+
			"  any_day_triggers_20m: %v\n"+
			"  total_notional: %s\n"+
			"  total_share_volume: %d\n"+
			"  total_executed_rows: %d\n"+
			"  total_triggers_200m: %v\n"+
			"  output: %s\n",
		stats.FilesProvided,
		stats.FilesProcessed,
		stats.FilesSkipped,
		cfg.Dedupe,
		stats.TotalRowsRead,
		stats.ExecutedStatusRows,
		stats.ExecutedRowsCounted,
		uniqueOrders,
		stats.DedupeDuplicates,
		dateRange,
		stats.MaxSingleDayNotional.StringFixed(2),
		stats.AnyDayTrigger20M,
		totalDollar.StringFixed(2),
		totalShares,
		totalRows,
		stats.TotalTrigger200M,
		cfg.OutPath,
	)
}
