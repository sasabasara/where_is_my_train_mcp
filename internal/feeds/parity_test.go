package feeds

import (
	"encoding/base64"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"whereismytrain/internal/gtfsrt"
	"whereismytrain/internal/jsx"
)

// Decode parity with the reference server.
//
// The reference server is the previous TypeScript implementation of this server
// (last present at commit c9a6b19). The scripts in testdata/gen recorded from it
// the expected values of this file, logparity_test.go, protectioncases_test.go
// and retry_test.go.
//
// testdata/parity holds, for every saved feed, what its decoder (protobufjs) made
// of it (see testdata/gen/dump-feeds.mjs). toObject renders the Go message in the
// same shape; the two must be identical, byte for byte. This pins what "unset"
// means in both decoders: a field appears in the dump only if it was on the wire,
// and here only if the Go pointer is non-nil.

// camelCase is protobufjs's util.camelCase, which names the object keys: an
// underscore followed by a lower-case letter is dropped and the letter raised.
// (Unlike protoc's JSON names, "_1" would keep its underscore.)
var snakeLetter = regexp.MustCompile(`_([a-z])`)

func camelCase(name string) string {
	if name == "" {
		return name
	}
	return name[:1] + snakeLetter.ReplaceAllStringFunc(name[1:], func(m string) string { return strings.ToUpper(m[1:]) })
}

// toObject is protobufjs's
// Message.toObject(m, { longs: String, enums: String, bytes: String, arrays: true }):
//   - keys are camelCase; an extension is "." + its full name
//   - arrays: true puts every repeated field first, present or not
//   - then the fields that are set, in field-number order
//   - enums are their names, or the number when the schema has no name for it
//   - 64-bit integers are decimal strings
func toObject(m protoreflect.Message) *jsx.Object {
	type field struct {
		fd  protoreflect.FieldDescriptor
		key string
	}
	var fields []field
	descriptors := m.Descriptor().Fields()
	for i := range descriptors.Len() {
		fd := descriptors.Get(i)
		fields = append(fields, field{fd, camelCase(string(fd.Name()))})
	}
	protoregistry.GlobalTypes.RangeExtensionsByMessage(m.Descriptor().FullName(), func(xt protoreflect.ExtensionType) bool {
		fd := xt.TypeDescriptor()
		parent := ""
		if p := fd.FullName().Parent(); p != "" {
			parent = string(p) + "."
		}
		fields = append(fields, field{fd, "." + parent + camelCase(string(fd.Name()))})
		return true
	})
	slices.SortStableFunc(fields, func(a, b field) int { return int(a.fd.Number()) - int(b.fd.Number()) })

	object := jsx.NewObject()
	for _, f := range fields {
		if f.fd.IsList() {
			list := m.Get(f.fd).List()
			values := make([]any, list.Len())
			for i := range values {
				values[i] = toValue(f.fd, list.Get(i))
			}
			object.Set(f.key, values)
		}
	}
	for _, f := range fields {
		if !f.fd.IsList() && m.Has(f.fd) {
			object.Set(f.key, toValue(f.fd, m.Get(f.fd)))
		}
	}
	return object
}

func toValue(fd protoreflect.FieldDescriptor, v protoreflect.Value) any {
	switch fd.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return toObject(v.Message())
	case protoreflect.EnumKind:
		if name := fd.Enum().Values().ByNumber(v.Enum()); name != nil {
			return string(name.Name())
		}
		return int32(v.Enum())
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return strconv.FormatInt(v.Int(), 10)
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return strconv.FormatUint(v.Uint(), 10)
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		f := v.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil // JSON.stringify
		}
		if f == 0 {
			return 0 // JSON.stringify(-0) is "0"
		}
		return f
	case protoreflect.BytesKind:
		return base64.StdEncoding.EncodeToString(v.Bytes())
	default:
		return v.Interface()
	}
}

// parityFeeds lists the saved feeds of one set (a directory of testdata).
func parityFeeds(t *testing.T, set string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("testdata", set, "*.pb.gz"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no feeds in testdata/%s (%v)", set, err)
	}
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = strings.TrimSuffix(filepath.Base(f), ".pb.gz")
	}
	return names
}

// goDump is the Go side of a parity dump: the header, then every entity.
func goDump(feed *gtfsrt.FeedMessage) []string {
	dump := []string{string(jsx.MustMarshal(toObject(feed.Header.ProtoReflect())))}
	for _, e := range feed.Entity {
		dump = append(dump, string(jsx.MustMarshal(toObject(e.ProtoReflect()))))
	}
	return dump
}

func protobufjsDump(t *testing.T, set, name string) []string {
	t.Helper()
	return strings.Split(strings.TrimSuffix(string(readGzip(t, "parity", set+"--"+name+".jsonl.gz")), "\n"), "\n")
}

func TestDecodeParity(t *testing.T) {
	sets := []struct {
		name string
		// feeds is how many feeds the set must have, so that a missing file is noticed.
		feeds int
	}{
		{"live", 8},                    // the 8 feeds, fetched 2026-12-26 18:38 UTC
		{"mta-numbered-2026-10-11", 3}, // before / partial / recovered
		{"edge", 8},                    // hand-encoded, see testdata/gen/make-edge-feeds.mjs
	}
	for _, set := range sets {
		names := parityFeeds(t, set.name)
		if len(names) != set.feeds {
			t.Errorf("testdata/%s has %d feeds, want %d", set.name, len(names), set.feeds)
		}
		for _, name := range names {
			t.Run(set.name+"/"+name, func(t *testing.T) {
				feed := decodeFeed(t, readGzip(t, set.name, name+".pb.gz"))
				got, want := goDump(feed), protobufjsDump(t, set.name, name)
				if len(got) != len(want) {
					t.Fatalf("%d entities, protobufjs decoded %d", len(got)-1, len(want)-1)
				}
				for i := range want {
					if got[i] != want[i] {
						what := "header"
						if i > 0 {
							what = "entity " + strconv.Itoa(i-1)
						}
						t.Fatalf("%s differs\n        Go: %s\nprotobufjs: %s", what, got[i], want[i])
					}
				}
				t.Logf("header and %d entities identical", len(feed.Entity))
			})
		}
	}
}

// Both decoders refuse these: a required field is missing somewhere, or the
// bytes are cut short. In the server that makes the feed a failed feed.
func TestDecodeRejected(t *testing.T) {
	list, err := os.ReadFile(filepath.Join("testdata", "parity", "rejected.txt"))
	if err != nil {
		t.Fatal(err)
	}
	protobufjs := map[string]string{}
	for _, line := range strings.Split(strings.TrimSuffix(string(list), "\n"), "\n") {
		name, message, _ := strings.Cut(line, "\t")
		protobufjs[name] = message
	}
	names := parityFeeds(t, "rejected")
	if len(names) != 11 || len(protobufjs) != len(names) {
		t.Errorf("%d rejected feeds, %d in rejected.txt, want 11 of each", len(names), len(protobufjs))
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			message, ok := protobufjs[name]
			if !ok {
				t.Fatal("not in rejected.txt: protobufjs was not seen to reject it")
			}
			err := proto.Unmarshal(readGzip(t, "rejected", name+".pb.gz"), &gtfsrt.FeedMessage{})
			if err == nil {
				t.Fatalf("decoded, but protobufjs fails with %q", message)
			}
			t.Logf("Go: %v; protobufjs: %s", err, message)
		})
	}
}

// Two inputs that no protobuf encoder produces, where the decoders are known
// to disagree. They are recorded so that the difference is a decision and not a
// surprise; the MTA feeds contain neither.
func TestDecodeKnownDifferences(t *testing.T) {
	cases := []struct {
		name string
		// goEntity and protobufjsEntity are the one entity as each side reads it.
		goEntity, protobufjsEntity string
	}{
		// A non-repeated message field sent twice: Go merges the two as the
		// protobuf encoding rules say, protobufjs keeps only the last.
		{"duplicate-message-field",
			`{"id":"e","tripUpdate":{"stopTimeUpdate":[],"trip":{"tripId":"T8","routeId":"A"}}}`,
			`{"id":"e","tripUpdate":{"stopTimeUpdate":[],"trip":{"routeId":"A"}}}`},
		// trip_id sent as a varint instead of a string: Go keeps it aside as an
		// unknown field, protobufjs reads it as a string anyway (of length 0).
		{"wrong-wire-type",
			`{"id":"e","tripUpdate":{"stopTimeUpdate":[],"trip":{"routeId":"A"}}}`,
			`{"id":"e","tripUpdate":{"stopTimeUpdate":[],"trip":{"tripId":"","routeId":"A"}}}`},
	}
	if names := parityFeeds(t, "divergent"); len(names) != len(cases) {
		t.Errorf("testdata/divergent has %d feeds, %d are described here", len(names), len(cases))
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := goDump(decodeFeed(t, readGzip(t, "divergent", c.name+".pb.gz")))
			want := protobufjsDump(t, "divergent", c.name)
			if len(got) != 2 || len(want) != 2 {
				t.Fatalf("%d and %d lines, want a header and one entity", len(got), len(want))
			}
			if got[0] != want[0] {
				t.Errorf("headers differ:\n        Go: %s\nprotobufjs: %s", got[0], want[0])
			}
			if got[1] != c.goEntity {
				t.Errorf("Go reads\n  %s\nwant\n  %s", got[1], c.goEntity)
			}
			if want[1] != c.protobufjsEntity {
				t.Errorf("protobufjs read\n  %s\nwant\n  %s", want[1], c.protobufjsEntity)
			}
		})
	}
}

// The same presence rules, seen through the struct fields the server reads
// (TestDecodeParity goes through reflection).
func TestPresenceInGeneratedStructs(t *testing.T) {
	t.Run("a field sent with its default value is set", func(t *testing.T) {
		feed := decodeFeed(t, readGzip(t, "edge", "explicit-defaults.pb.gz"))
		if feed.Header.Timestamp == nil || *feed.Header.Timestamp != 0 {
			t.Error("header timestamp 0 should be set")
		}
		if got := headerTime(feed.Header); got != 0 {
			t.Errorf("headerTime = %v, want 0 (Number(\"0\") * 1000), not NaN", got)
		}
		e := feed.Entity[0]
		if e.IsDeleted == nil || *e.IsDeleted {
			t.Error("is_deleted false should be set")
		}
		trip := e.TripUpdate.Trip
		if trip.ScheduleRelationship == nil || *trip.ScheduleRelationship != gtfsrt.TripDescriptor_SCHEDULED {
			t.Error("trip schedule_relationship SCHEDULED should be set")
		}
		if trip.RouteId == nil || *trip.RouteId != "" || trip.DirectionId == nil {
			t.Error("empty route_id and direction_id 0 should be set")
		}
		stop := e.TripUpdate.StopTimeUpdate[0]
		if stop.StopSequence == nil || *stop.StopSequence != 0 || stop.StopId == nil {
			t.Error("stop_sequence 0 and empty stop_id should be set")
		}
		if stop.ScheduleRelationship == nil || *stop.ScheduleRelationship != gtfsrt.TripUpdate_StopTimeUpdate_SCHEDULED {
			t.Error("stop schedule_relationship SCHEDULED should be set")
		}
		if stop.Arrival == nil || stop.Arrival.Time != nil {
			t.Error("an empty arrival is present and has no time")
		}
		if stop.Departure.Time == nil || *stop.Departure.Time != -5 {
			t.Error("departure time -5 should be set")
		}
	})

	t.Run("a field that was not sent is nil, whatever its getter returns", func(t *testing.T) {
		feed := decodeFeed(t, readGzip(t, "edge", "explicit-defaults.pb.gz"))
		e := feed.Entity[1]
		trip, stop := e.TripUpdate.Trip, e.TripUpdate.StopTimeUpdate[0]
		if e.IsDeleted != nil || trip.TripId != nil || trip.RouteId != nil || trip.ScheduleRelationship != nil {
			t.Error("unset entity and trip fields should be nil")
		}
		if stop.StopSequence != nil || stop.StopId != nil || stop.ScheduleRelationship != nil || stop.Arrival != nil || stop.Departure != nil {
			t.Error("unset stop fields should be nil")
		}
		// The getters hide the difference, which is why the service avoids them
		// wherever "unset" has a meaning of its own.
		if trip.GetScheduleRelationship() != gtfsrt.TripDescriptor_SCHEDULED || stop.GetScheduleRelationship() != gtfsrt.TripUpdate_StopTimeUpdate_SCHEDULED {
			t.Error("getters return the proto default for an unset field")
		}
		if canceledOrDeleted(trip) || stopIs(stop, gtfsrt.TripUpdate_StopTimeUpdate_SCHEDULED) {
			t.Error("an unset relationship is neither canceled nor SCHEDULED")
		}
		if got := headerTime(&gtfsrt.FeedHeader{}); !math.IsNaN(got) {
			t.Errorf("headerTime without a timestamp = %v, want NaN", got)
		}
	})

	t.Run("an enum number the schema does not know stays a number", func(t *testing.T) {
		feed := decodeFeed(t, readGzip(t, "edge", "unknown-enums.pb.gz"))
		trip := feed.Entity[0].TripUpdate.Trip
		if trip.ScheduleRelationship == nil || int32(*trip.ScheduleRelationship) != 99 {
			t.Errorf("trip schedule_relationship = %v, want the number 99", trip.ScheduleRelationship)
		}
		if canceledOrDeleted(trip) {
			t.Error("99 is not CANCELED or DELETED")
		}
		stops := feed.Entity[0].TripUpdate.StopTimeUpdate
		if stops[0].ScheduleRelationship == nil || int32(*stops[0].ScheduleRelationship) != 42 {
			t.Errorf("stop schedule_relationship = %v, want the number 42", stops[0].ScheduleRelationship)
		}
		for _, rel := range []gtfsrt.TripUpdate_StopTimeUpdate_ScheduleRelationship{
			gtfsrt.TripUpdate_StopTimeUpdate_SCHEDULED, gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED, gtfsrt.TripUpdate_StopTimeUpdate_NO_DATA,
		} {
			if stopIs(stops[0], rel) {
				t.Errorf("42 is not %v", rel)
			}
		}
		if !stopIs(stops[1], gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED) || !stopIs(stops[2], gtfsrt.TripUpdate_StopTimeUpdate_NO_DATA) {
			t.Error("SKIPPED and NO_DATA should be recognised")
		}
		status := feed.Entity[1].Vehicle.CurrentStatus
		if status == nil || int32(*status) != 9 {
			t.Errorf("vehicle current_status = %v, want the number 9", status)
		}
	})

	// What the lead engineer measured on a live sample: most trips have no
	// schedule_relationship and many vehicles no current_status.
	t.Run("the live feeds leave most optional fields unset", func(t *testing.T) {
		var trips, tripsUnset, vehicles, vehiclesUnset int
		for _, name := range parityFeeds(t, "live") {
			for _, e := range decodeFeed(t, readGzip(t, "live", name+".pb.gz")).Entity {
				if e.TripUpdate != nil {
					trips++
					if e.TripUpdate.Trip.ScheduleRelationship == nil {
						tripsUnset++
					}
				}
				if e.Vehicle != nil {
					vehicles++
					if e.Vehicle.CurrentStatus == nil {
						vehiclesUnset++
					}
				}
			}
		}
		t.Logf("%d of %d trips have no schedule_relationship; %d of %d vehicles have no current_status",
			tripsUnset, trips, vehiclesUnset, vehicles)
		if tripsUnset == 0 || vehiclesUnset == 0 {
			t.Error("expected unset fields in the live sample")
		}
	})
}
