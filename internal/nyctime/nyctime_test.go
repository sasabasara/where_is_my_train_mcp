package nyctime

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"strconv"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Cases written by hand
// ---------------------------------------------------------------------------

func utc(year int, month time.Month, day, hour, minute, second int) time.Time {
	return time.Date(year, month, day, hour, minute, second, 0, time.UTC)
}

func TestGetServiceContext(t *testing.T) {
	// GetServiceContext (New York time, regardless of the process's time zone)
	t.Run("8:22pm ET Wednesday is evening, not late night", func(t *testing.T) {
		ctx := GetServiceContext(utc(2026, 9, 24, 0, 22, 0))
		if ctx.TimeOfDay != "evening" || ctx.IsWeekend || ctx.ServiceNote != "" {
			t.Errorf("got %+v", ctx)
		}
	})

	t.Run("1am ET Thursday is late night", func(t *testing.T) {
		ctx := GetServiceContext(utc(2026, 9, 24, 5, 0, 0))
		if ctx.TimeOfDay != "late_night" {
			t.Errorf("timeOfDay = %q", ctx.TimeOfDay)
		}
		if !regexp.MustCompile(`Late night`).MatchString(ctx.ServiceNote) {
			t.Errorf("serviceNote = %q", ctx.ServiceNote)
		}
	})

	t.Run("Friday 9pm ET is not the weekend yet (Saturday in UTC)", func(t *testing.T) {
		ctx := GetServiceContext(utc(2026, 9, 26, 1, 0, 0))
		if ctx.IsWeekend {
			t.Errorf("got %+v", ctx)
		}
	})
}

func TestNewYorkISOTimes(t *testing.T) {
	t.Run("formats instants in New York time with the right offset, summer and winter", func(t *testing.T) {
		if got := NycIso(utc(2026, 10, 12, 0, 33, 40).UnixMilli()); got != "2026-10-11T20:33:40-04:00" {
			t.Errorf("got %q", got)
		}
		if got := NycIso(utc(2026, 12, 1, 17, 5, 0).UnixMilli()); got != "2026-12-01T12:05:00-05:00" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("converts the MTA elevator feed format, which is New York local time", func(t *testing.T) {
		for _, c := range []struct{ in, want string }{
			{"10/03/2026 07:20:00 PM", "2026-10-03T19:20:00-04:00"},
			{"12/24/2026 12:00:00 AM", "2026-12-24T00:00:00-05:00"},
			{"11/01/2026 12:30:00 PM", "2026-11-01T12:30:00-05:00"}, // DST ended 2am that day
		} {
			got, ok, err := MtaLocalTimeToIso(c.in)
			if err != nil || !ok || got != c.want {
				t.Errorf("MtaLocalTimeToIso(%q) = %q, %v, %v; want %q", c.in, got, ok, err, c.want)
			}
		}
		for _, in := range []string{"", "soon"} {
			got, ok, err := MtaLocalTimeToIso(in)
			if err != nil || ok || got != "" {
				t.Errorf("MtaLocalTimeToIso(%q) = %q, %v, %v; want null", in, got, ok, err)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// Golden tests: testdata/golden.json.gz (gzipped JSON) was recorded from the
// previous TypeScript implementation of this server with a script that is no
// longer in the repository; both are in git history at commit c9a6b19. Every
// input is replayed here.
// ---------------------------------------------------------------------------

type series struct {
	Start  int64             `json:"start"`
	Step   int64             `json:"step"`
	Values []json.RawMessage `json:"values"`
}

type golden struct {
	DstChanges    []int64             `json:"dstChanges"`
	IsoSeries     []series            `json:"isoSeries"`
	IsoPoints     [][]json.RawMessage `json:"isoPoints"`
	IsoNumbers    [][]json.RawMessage `json:"isoNumbers"`
	ContextSeries []series            `json:"contextSeries"`
	ContextPoints [][]json.RawMessage `json:"contextPoints"`
	MtaCases      [][]json.RawMessage `json:"mtaCases"`
	MtaNullish    []*string           `json:"mtaNullish"`
}

func loadGolden(t *testing.T) *golden {
	t.Helper()
	file, err := os.Open("testdata/golden.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	unzipped, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(unzipped)
	if err != nil {
		t.Fatal(err)
	}
	var g golden
	if err := json.Unmarshal(data, &g); err != nil {
		t.Fatal(err)
	}
	return &g
}

// outcome is a golden result: a string, null, or {"throws": "TypeError"}.
type outcome struct {
	value  string
	isNull bool
	throws string
}

func parseOutcome(t *testing.T, raw json.RawMessage) outcome {
	t.Helper()
	if string(raw) == "null" {
		return outcome{isNull: true}
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return outcome{value: s}
	}
	var thrown struct {
		Throws string `json:"throws"`
	}
	if err := json.Unmarshal(raw, &thrown); err != nil || thrown.Throws == "" {
		t.Fatalf("unexpected golden outcome %s", raw)
	}
	return outcome{throws: thrown.Throws}
}

func mustInt(t *testing.T, raw json.RawMessage) int64 {
	t.Helper()
	n, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil {
		t.Fatalf("golden integer %s: %v", raw, err)
	}
	return n
}

func mustString(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("golden string %s: %v", raw, err)
	}
	return s
}

// nycIsoPanics reports what NycIso panicked with, if it did.
func nycIsoPanics(ms int64) (got string, panicked any) {
	defer func() { panicked = recover() }()
	return NycIso(ms), nil
}

func TestGoldenNycIso(t *testing.T) {
	g := loadGolden(t)
	checked, failures := 0, 0
	fail := func(format string, args ...any) {
		failures++
		if failures <= 20 {
			t.Errorf(format, args...)
		}
	}

	for _, s := range g.IsoSeries {
		for i, raw := range s.Values {
			ms := s.Start + int64(i)*s.Step
			want := mustString(t, raw)
			if got := NycIso(ms); got != want {
				fail("NycIso(%d) = %q, want %q", ms, got, want)
			}
			checked++
		}
	}

	for _, p := range g.IsoPoints {
		ms := mustInt(t, p[0])
		want := parseOutcome(t, p[1])
		got, err := NycIsoNumber(float64(ms))
		if want.throws != "" {
			if want.throws != "RangeError" || !errors.Is(err, ErrInvalidTime) {
				fail("NycIsoNumber(%d) = %q, %v; the reference server throws %s", ms, got, err, want.throws)
			}
			if _, panicked := nycIsoPanics(ms); panicked != ErrInvalidTime {
				fail("NycIso(%d) should panic with ErrInvalidTime, got %v", ms, panicked)
			}
		} else {
			if err != nil || got != want.value {
				fail("NycIsoNumber(%d) = %q, %v; want %q", ms, got, err, want.value)
			}
			if got, panicked := nycIsoPanics(ms); panicked != nil || got != want.value {
				fail("NycIso(%d) = %q (panic %v), want %q", ms, got, panicked, want.value)
			}
		}
		checked++
	}

	for _, p := range g.IsoNumbers {
		text := mustString(t, p[0])
		x, err := strconv.ParseFloat(text, 64)
		if err != nil {
			t.Fatalf("golden number %q: %v", text, err)
		}
		want := parseOutcome(t, p[1])
		got, err := NycIsoNumber(x)
		if want.throws != "" {
			if !errors.Is(err, ErrInvalidTime) {
				fail("NycIsoNumber(%s) = %q, %v; the reference server throws %s", text, got, err, want.throws)
			}
		} else if err != nil || got != want.value {
			fail("NycIsoNumber(%s) = %q, %v; want %q", text, got, err, want.value)
		}
		checked++
	}

	if failures > 20 {
		t.Errorf("... and %d more failures", failures-20)
	}
	if checked < 30000 {
		t.Errorf("only %d nycIso cases in the golden file", checked)
	}
	t.Logf("%d nycIso comparisons", checked)
}

// The four DST changes of 2026-2027 are where the golden file says they are,
// and the offset flips exactly there.
func TestGoldenDSTChanges(t *testing.T) {
	g := loadGolden(t)
	want := []struct{ before, at string }{
		{"2026-03-08T01:59:59-05:00", "2026-03-08T03:00:00-04:00"},
		{"2026-11-01T01:59:59-04:00", "2026-11-01T01:00:00-05:00"},
		{"2027-03-14T01:59:59-05:00", "2027-03-14T03:00:00-04:00"},
		{"2027-11-07T01:59:59-04:00", "2027-11-07T01:00:00-05:00"},
	}
	if len(g.DstChanges) != len(want) {
		t.Fatalf("golden has %d DST changes", len(g.DstChanges))
	}
	for i, at := range g.DstChanges {
		if got := NycIso(at - 1000); got != want[i].before {
			t.Errorf("second before change %d: %q, want %q", i, got, want[i].before)
		}
		if got := NycIso(at); got != want[i].at {
			t.Errorf("at change %d: %q, want %q", i, got, want[i].at)
		}
	}
}

func TestGoldenServiceContext(t *testing.T) {
	g := loadGolden(t)
	checked := 0
	check := func(ms int64, fields []json.RawMessage) {
		t.Helper()
		wantHour := int(mustInt(t, fields[0]))
		wantWeekday := mustString(t, fields[1])
		var wantWeekend bool
		if err := json.Unmarshal(fields[2], &wantWeekend); err != nil {
			t.Fatal(err)
		}
		wantCtx := ServiceContext{IsWeekend: wantWeekend, TimeOfDay: mustString(t, fields[3]), ServiceNote: mustString(t, fields[4])}

		now := time.UnixMilli(ms)
		hour, weekday := NycTime(now)
		if hour != wantHour || weekday != wantWeekday {
			t.Errorf("NycTime(%d) = %d %s, want %d %s", ms, hour, weekday, wantHour, wantWeekday)
		}
		if got := GetServiceContext(now); got != wantCtx {
			t.Errorf("GetServiceContext(%d) = %+v, want %+v", ms, got, wantCtx)
		}
		checked++
	}

	for _, s := range g.ContextSeries {
		for i, raw := range s.Values {
			var fields []json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				t.Fatal(err)
			}
			check(s.Start+int64(i)*s.Step, fields)
		}
	}
	for _, p := range g.ContextPoints {
		check(mustInt(t, p[0]), p[1:])
	}
	if checked < 5000 {
		t.Errorf("only %d service context cases in the golden file", checked)
	}
	t.Logf("%d nycTime/getServiceContext comparisons", checked)
}

// The field order is the key order of the JSON.
func TestServiceContextJSON(t *testing.T) {
	b, err := json.Marshal(GetServiceContext(utc(2026, 9, 24, 14, 0, 0)))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"isWeekend":false,"timeOfDay":"midday","serviceNote":""}`; string(b) != want {
		t.Errorf("got %s, want %s", b, want)
	}
}

func TestGoldenMtaLocalTimeToIso(t *testing.T) {
	g := loadGolden(t)
	nulls, throws := 0, 0
	for _, c := range g.MtaCases {
		text := mustString(t, c[0])
		want := parseOutcome(t, c[1])
		got, ok, err := MtaLocalTimeToIso(text)
		switch {
		case want.throws != "":
			throws++
			if want.throws != "TypeError" || !errors.Is(err, ErrOffsetWithSeconds) || ok {
				t.Errorf("MtaLocalTimeToIso(%q) = %q, %v, %v; the reference server throws %s", text, got, ok, err, want.throws)
			}
		case want.isNull:
			nulls++
			if err != nil || ok || got != "" {
				t.Errorf("MtaLocalTimeToIso(%q) = %q, %v, %v; want null", text, got, ok, err)
			}
		default:
			if err != nil || !ok || got != want.value {
				t.Errorf("MtaLocalTimeToIso(%q) = %q, %v, %v; want %q", text, got, ok, err, want.value)
			}
		}
	}
	// The recording also has null and a missing value as inputs; both give null, like ""
	for _, want := range g.MtaNullish {
		if want != nil {
			t.Errorf("golden: mtaLocalTimeToIso(null/undefined) = %q", *want)
		}
	}
	if len(g.MtaCases) < 5000 || nulls < 30 || throws < 50 {
		t.Errorf("golden coverage too small: %d cases, %d null, %d throwing", len(g.MtaCases), nulls, throws)
	}
	t.Logf("%d mtaLocalTimeToIso comparisons (%d null, %d throwing)", len(g.MtaCases), nulls, throws)
}
