package main

import (
	"encoding/csv"
	"strings"
	"testing"
	"time"

	_ "time/tzdata"

	"github.com/shopspring/decimal"
)

func mustET(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	return loc
}

func TestParseQuantity(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		ok   bool
	}{
		{"5,000 Shares", 5000, true},
		{"400 Shares", 400, true},
		{"   10   Shares  ", 10, true},
		{"-1,000 Shares", -1000, true},
		{"1,234,567", 1234567, true},
		{"Shares", 0, false},
		{"-", 0, false},
		{"", 0, false},
	}

	for _, tc := range cases {
		got, err := parseQuantity(tc.in)
		if tc.ok && err != nil {
			t.Fatalf("parseQuantity(%q) unexpected err: %v", tc.in, err)
		}
		if !tc.ok && err == nil {
			t.Fatalf("parseQuantity(%q) expected err, got %d", tc.in, got)
		}
		if tc.ok && got != tc.want {
			t.Fatalf("parseQuantity(%q) got %d want %d", tc.in, got, tc.want)
		}
	}
}

func TestParsePrice(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"$82.8805", "82.8805", true},
		{"82.88", "82.88", true},
		{"Limit $38,750.00", "38750.00", true},
		{"-", "", false},
		{"", "", false},
	}

	for _, tc := range cases {
		got, err := parsePrice(tc.in)
		if tc.ok && err != nil {
			t.Fatalf("parsePrice(%q) unexpected err: %v", tc.in, err)
		}
		if !tc.ok && err == nil {
			t.Fatalf("parsePrice(%q) expected err, got %s", tc.in, got.String())
		}
		if tc.ok && got.String() != tc.want {
			t.Fatalf("parsePrice(%q) got %s want %s", tc.in, got.String(), tc.want)
		}
	}
}

func TestParseTimeET(t *testing.T) {
	loc := mustET(t)
	tt, err := parseTimeET("12:12 PM 01/15/2026", loc)
	if err != nil {
		t.Fatalf("parseTimeET err: %v", err)
	}
	if tt.In(loc).Format("2006-01-02") != "2026-01-15" {
		t.Fatalf("date bucket mismatch: got %s", tt.In(loc).Format("2006-01-02"))
	}
}

func TestProcessCSVReader_AggregationAndDedupe(t *testing.T) {
	loc := mustET(t)
	cfg := Config{Dedupe: true, Strict: false, Verbose: false}
	agg := map[string]*DayTotals{}
	seen := map[string]struct{}{}
	stats := &Stats{MaxSingleDayNotional: decimal.NewFromInt(0)}
	warn := WarnLogger{Verbose: false}

	sample := `Symbol,Strategy Name,Name of security,Status,Action,Quantity|Face Value,Price,Timing,Fill Price,Fill Price is Average,Time and Date(ET),Last Activity Date(ET),Reinvest Capital Gains,Order Number
AAPL,,APPLE INC,Filled,Buy,"1,000 Shares",Market,Day,$10.00,Yes,9:30 AM 01/02/2026,9:30 AM 01/02/2026,,1
AAPL,,APPLE INC,Filled,Sell,"500 Shares",Market,Day,$11.00,Yes,10:00 AM 01/02/2026,10:00 AM 01/02/2026,,2
AAPL,,APPLE INC,Canceled,Buy,"100 Shares",Market,Day,-,No,10:05 AM 01/02/2026,10:05 AM 01/02/2026,,3
MSFT,,MICROSOFT CORP,Closed partial fill,Sell,"0 Shares",Limit $100.00,Day,$100.00,No,11:00 AM 01/03/2026,11:00 AM 01/03/2026,,4
MSFT,,MICROSOFT CORP,Closed partial fill,Sell,"100 Shares",Limit $100.00,Day,-,No,11:01 AM 01/03/2026,11:01 AM 01/03/2026,,5
MSFT,,MICROSOFT CORP,Closed partial fill,Sell,"100 Shares",Limit $100.00,Day,$100.00,No,11:02 AM 01/03/2026,11:02 AM 01/03/2026,,5
AAPL,,APPLE INC,Filled,Buy,"1,000 Shares",Market,Day,$10.00,Yes,9:30 AM 01/02/2026,9:30 AM 01/02/2026,,1
`

	r := csv.NewReader(strings.NewReader(sample))
	if err := processCSVReader(r, "sample.csv", cfg, loc, agg, seen, stats, warn); err != nil {
		t.Fatalf("processCSVReader err: %v", err)
	}

	// Expected:
	// 2026-01-02: 1000*10 + 500*11 = 15500; shares 1500; rows 2 (duplicate order 1 should be deduped)
	// 2026-01-03: only the valid closed partial fill with qty=100, price=100, order=5 => 10000; shares 100; rows 1
	d1 := agg["2026-01-02"]
	if d1 == nil {
		t.Fatalf("missing day 2026-01-02")
	}
	if d1.Dollar.String() != "15500" {
		t.Fatalf("day1 dollar got %s want 15500", d1.Dollar.String())
	}
	if d1.Shares != 1500 {
		t.Fatalf("day1 shares got %d want 1500", d1.Shares)
	}
	if d1.Rows != 2 {
		t.Fatalf("day1 rows got %d want 2", d1.Rows)
	}

	d2 := agg["2026-01-03"]
	if d2 == nil {
		t.Fatalf("missing day 2026-01-03")
	}
	if d2.Dollar.String() != "10000" {
		t.Fatalf("day2 dollar got %s want 10000", d2.Dollar.String())
	}
	if d2.Shares != 100 {
		t.Fatalf("day2 shares got %d want 100", d2.Shares)
	}
	if d2.Rows != 1 {
		t.Fatalf("day2 rows got %d want 1", d2.Rows)
	}

	if stats.DedupeDuplicates != 1 {
		t.Fatalf("dedupe duplicates got %d want 1", stats.DedupeDuplicates)
	}
	if int64(len(seen)) != 3 {
		t.Fatalf("unique seen keys got %d want 3", len(seen))
	}
}
