package feeds

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"whereismytrain/internal/compat"
)

// The typed structs must find every field the tools read, under the feed's own
// key. A feed is decoded twice, typed and as plain JSON, and every typed leaf
// is compared with the plain value: present or absent, and the same value.

// typedReader compares typed leaves with plain JSON objects.
type typedReader struct {
	t        testing.TB
	compared int
}

func (r *typedReader) same(where string, got Value, object map[string]any, key string) {
	r.t.Helper()
	r.compared++
	want, present := object[key]
	if got.Defined() != present {
		r.t.Errorf("%s.%s: present = %v, want %v", where, key, got.Defined(), present)
		return
	}
	if !present {
		return
	}
	if gotJSON, wantJSON := compat.MustMarshal(got), compat.MustMarshal(want); string(gotJSON) != string(wantJSON) {
		r.t.Errorf("%s.%s = %s, want %s", where, key, gotJSON, wantJSON)
	}
}

func plainObject(v any) map[string]any { o, _ := v.(map[string]any); return o }
func plainArray(v any) []any           { a, _ := v.([]any); return a }

// compareAlerts decodes an alerts feed both ways and returns the typed feed.
func compareAlerts(t testing.TB, body []byte) *AlertFeed {
	t.Helper()
	r := &typedReader{t: t}
	feed, err := decodeAlerts(body)
	if err != nil {
		t.Fatal(err)
	}
	var plain map[string]any
	if err := json.Unmarshal(body, &plain); err != nil {
		t.Fatal(err)
	}
	entities := plainArray(plain["entity"])
	if len(feed.Entity) != len(entities) || len(entities) == 0 {
		t.Fatalf("%d entities, want %d", len(feed.Entity), len(entities))
	}
	text := func(where string, got AlertText, want any) {
		translations := plainArray(plainObject(want)["translation"])
		if len(got.Translation) != len(translations) {
			t.Errorf("%s: %d translations, want %d", where, len(got.Translation), len(translations))
			return
		}
		for i, tr := range got.Translation {
			r.same(where, tr.Text, plainObject(translations[i]), "text")
			r.same(where, tr.Language, plainObject(translations[i]), "language")
		}
	}
	for i, e := range feed.Entity {
		where := e.ID.String()
		r.same(where, e.ID, plainObject(entities[i]), "id")
		alert := plainObject(plainObject(entities[i])["alert"])
		if (e.Alert != nil) != (alert != nil) {
			t.Fatalf("%s: alert present = %v, want %v", where, e.Alert != nil, alert != nil)
		}
		if e.Alert == nil {
			continue
		}
		periods := plainArray(alert["active_period"])
		if len(e.Alert.ActivePeriod) != len(periods) {
			t.Errorf("%s: %d periods, want %d", where, len(e.Alert.ActivePeriod), len(periods))
			continue
		}
		for j, p := range e.Alert.ActivePeriod {
			r.same(where, p.Start, plainObject(periods[j]), "start")
			r.same(where, p.End, plainObject(periods[j]), "end")
		}
		informed := plainArray(alert["informed_entity"])
		if len(e.Alert.InformedEntity) != len(informed) {
			t.Errorf("%s: %d informed entities, want %d", where, len(e.Alert.InformedEntity), len(informed))
			continue
		}
		for j, ie := range e.Alert.InformedEntity {
			r.same(where, ie.RouteID, plainObject(informed[j]), "route_id")
			r.same(where, ie.StopID, plainObject(informed[j]), "stop_id")
			r.same(where, ie.Mercury.SortOrder, plainObject(plainObject(informed[j])["transit_realtime.mercury_entity_selector"]), "sort_order")
		}
		text(where, e.Alert.HeaderText, alert["header_text"])
		text(where, e.Alert.DescriptionText, alert["description_text"])
		mercury := plainObject(alert["transit_realtime.mercury_alert"])
		r.same(where, e.Alert.Mercury.AlertType, mercury, "alert_type")
		r.same(where, e.Alert.Mercury.UpdatedAt, mercury, "updated_at")
	}
	t.Logf("%d alerts, %d fields compared", len(feed.Entity), r.compared)
	return feed
}

func compareOutages(t testing.TB, body []byte) []EquipmentOutage {
	t.Helper()
	r := &typedReader{t: t}
	rows, err := decodeRows[EquipmentOutage](body, "invalid")
	if err != nil {
		t.Fatal(err)
	}
	var plain []any
	if err := json.Unmarshal(body, &plain); err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(plain) || len(plain) == 0 {
		t.Fatalf("%d rows, want %d", len(rows), len(plain))
	}
	for i, row := range rows {
		o, where := plainObject(plain[i]), row.Equipment.String()
		r.same(where, row.Station, o, "station")
		r.same(where, row.TrainNo, o, "trainno")
		r.same(where, row.Equipment, o, "equipment")
		r.same(where, row.EquipmentType, o, "equipmenttype")
		r.same(where, row.Serving, o, "serving")
		r.same(where, row.ADA, o, "ADA")
		r.same(where, row.OutageDate, o, "outagedate")
		r.same(where, row.EstimatedReturnToService, o, "estimatedreturntoservice")
		r.same(where, row.Reason, o, "reason")
		r.same(where, row.IsUpcomingOutage, o, "isupcomingoutage")
	}
	t.Logf("%d outages, %d fields compared", len(rows), r.compared)
	return rows
}

func compareEquipment(t testing.TB, body []byte) []Equipment {
	t.Helper()
	r := &typedReader{t: t}
	rows, err := decodeRows[Equipment](body, "invalid")
	if err != nil {
		t.Fatal(err)
	}
	var plain []any
	if err := json.Unmarshal(body, &plain); err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(plain) || len(plain) == 0 {
		t.Fatalf("%d rows, want %d", len(rows), len(plain))
	}
	for i, row := range rows {
		o, where := plainObject(plain[i]), row.EquipmentNo.String()
		r.same(where, row.Station, o, "station")
		r.same(where, row.TrainNo, o, "trainno")
		r.same(where, row.EquipmentNo, o, "equipmentno")
		r.same(where, row.EquipmentType, o, "equipmenttype")
		r.same(where, row.IsActive, o, "isactive")
		r.same(where, row.AlternativeRoute, o, "alternativeroute")
	}
	t.Logf("%d rows, %d fields compared", len(rows), r.compared)
	return rows
}

// The typed structs on the saved fixtures of the three JSON feeds.
func TestJSONTypesReadTheFeeds(t *testing.T) {
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("testdata", "json", name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	t.Run("subway-alerts.json", func(t *testing.T) {
		feed := compareAlerts(t, read("subway-alerts.json"))

		// The reads the alert parser makes, on the first alerts of the fixture.
		first := feed.Entity[0]
		if !first.ID.Is("lmm:alert:268749:26") {
			t.Errorf("id = %v", first.ID)
		}
		if order, ok := first.Alert.InformedEntity[0].Mercury.SortOrder.Str(); !ok || order != "MTASBWY:A:26" {
			t.Errorf("sort_order = %q, %v", order, ok)
		}
		period := first.Alert.ActivePeriod[0]
		if !period.Start.Truthy() || period.Start.Number()*1000 != 1790208715000 || period.End.Number()*1000 != 1790210700000 {
			t.Errorf("period = %v to %v", period.Start, period.End)
		}
		if open := feed.Entity[1].Alert.ActivePeriod[0].End; open.Defined() || open.Truthy() {
			t.Errorf("an open-ended period has end %v, want it absent", open)
		}
		if !first.Alert.Mercury.AlertType.Is("Delays") || first.Alert.Mercury.UpdatedAt.Number() != 1790209404 {
			t.Errorf("mercury = %+v", first.Alert.Mercury)
		}
	})

	t.Run("ene-outages.json", func(t *testing.T) {
		rows := compareOutages(t, read("ene-outages.json"))
		if !rows[0].Station.Is("21 St-Queensbridge") || !rows[0].ADA.Is("Y") || !rows[2].IsUpcomingOutage.Is("Y") {
			t.Errorf("rows = %+v", rows[:3])
		}
	})

	t.Run("ene-equipments.json", func(t *testing.T) {
		rows := compareEquipment(t, read("ene-equipments.json"))
		if !rows[0].EquipmentNo.Is("ES101") || !rows[0].IsActive.Is("Y") || rows[0].AlternativeRoute.Truthy() || !rows[1].AlternativeRoute.Truthy() {
			t.Errorf("rows = %+v", rows[:2])
		}
	})

	// Shapes the feeds do not have today but that must be read without an error.
	t.Run("absent, null and odd values", func(t *testing.T) {
		feed, err := decodeAlerts([]byte(`{"entity":[
			{"id":"no alert"},
			{"id":"null alert","alert":null},
			null,
			{"id":"bare","alert":{}},
			{"id":"nulls","alert":{"active_period":null,"informed_entity":null,"header_text":null,
				"transit_realtime.mercury_alert":null}},
			{"id":7,"alert":{"active_period":[{"start":"1790208715","end":0}],
				"informed_entity":[{"route_id":null,"transit_realtime.mercury_entity_selector":{"sort_order":26}}],
				"header_text":{"translation":[{"text":"only text"}]}}}
		]}`))
		if err != nil {
			t.Fatal(err)
		}
		if len(feed.Entity) != 6 {
			t.Fatalf("%d entities, want 6", len(feed.Entity))
		}
		for i := range 3 {
			if feed.Entity[i].Alert != nil {
				t.Errorf("entity %d has an alert", i)
			}
		}
		for _, e := range feed.Entity[3:5] {
			a := e.Alert
			if a == nil || len(a.ActivePeriod) != 0 || len(a.InformedEntity) != 0 || len(a.HeaderText.Translation) != 0 ||
				a.Mercury.AlertType.Defined() || a.Mercury.UpdatedAt.Truthy() {
				t.Errorf("%v: alert = %+v, want an alert with nothing in it", e.ID, a)
			}
		}
		odd := feed.Entity[5]
		if _, isString := odd.ID.Str(); isString || odd.ID.Number() != 7 {
			t.Errorf("a numeric id is kept as a number: %v", odd.ID)
		}
		period := odd.Alert.ActivePeriod[0]
		if period.Start.Number()*1000 != 1790208715000 || period.End.Truthy() {
			t.Errorf("a start that arrives as a string still reads as a number; end 0 is falsy: %v, %v", period.Start, period.End)
		}
		selector := odd.Alert.InformedEntity[0]
		if _, isString := selector.Mercury.SortOrder.Str(); isString || !selector.RouteID.IsNull() || selector.StopID.Defined() {
			t.Errorf("selector = %+v", selector)
		}
		if tr := odd.Alert.HeaderText.Translation[0]; !tr.Text.Is("only text") || tr.Language.Defined() {
			t.Errorf("translation = %+v", tr)
		}
	})
}
