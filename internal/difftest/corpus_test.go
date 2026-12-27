package difftest

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every corpus on disk loads, is complete, and (for the recorded parts) still has the bytes
// that record.mjs wrote.
func TestCorpora(t *testing.T) {
	names, err := library.Names()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"A", "B", "B-partial", "C"} {
		if _, ok := indexOf(names, want); !ok {
			t.Errorf("corpus %s is missing under testdata/corpus", want)
		}
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			c, err := library.Corpus(name)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(c.URLs()); got != 13 {
				t.Errorf("%d URLs recorded, want 13 (8 feeds, alerts, outages, equipment, stations, GTFS zip)", got)
			}
			for _, key := range []string{"feed:nqrw", "feed:1234567s", "feed:g", "feed:ace", "feed:bdfm", "feed:jz", "feed:l", "feed:si",
				"alerts", "outages", "equipment", "stations", "gtfs"} {
				rec, ok := c.ByKey(key)
				if !ok {
					t.Errorf("no response recorded for %s", key)
					continue
				}
				if c.Derived == "" && (rec.Status != 200 || len(rec.Body) == 0) {
					t.Errorf("%s: status %d with %d bytes in a recorded corpus", key, rec.Status, len(rec.Body))
				}
			}

			// meta.json carries the SHA-256 of every recorded body.
			raw, err := os.ReadFile(filepath.Join(testdata, "corpus", name, "meta.json"))
			if err != nil {
				t.Fatal(err)
			}
			var meta struct {
				Responses map[string]struct {
					Key    string `json:"key"`
					SHA256 string `json:"sha256"`
					Bytes  int    `json:"bytes"`
				} `json:"responses"`
			}
			if err := json.Unmarshal(raw, &meta); err != nil {
				t.Fatal(err)
			}
			for url, m := range meta.Responses {
				rec, _ := c.Lookup(url)
				if len(rec.Body) != m.Bytes {
					t.Errorf("%s: %d bytes on disk, meta.json says %d", m.Key, len(rec.Body), m.Bytes)
				}
				if sum := sha256.Sum256(rec.Body); m.SHA256 != "" && hex.EncodeToString(sum[:]) != m.SHA256 {
					t.Errorf("%s: body does not match the SHA-256 in meta.json", m.Key)
				}
			}

			if c.Derived != "" {
				return
			}
			// The static GTFS zip is a real zip holding exactly the three files the server reads.
			gtfs, _ := c.ByKey("gtfs")
			zr, err := zip.NewReader(bytes.NewReader(gtfs.Body), int64(len(gtfs.Body)))
			if err != nil {
				t.Fatalf("gtfs: %v", err)
			}
			found := map[string]int{}
			for _, f := range zr.File {
				rc, err := f.Open()
				if err != nil {
					t.Fatalf("gtfs: %s: %v", f.Name, err)
				}
				data, err := io.ReadAll(rc)
				rc.Close()
				if err != nil {
					t.Fatalf("gtfs: %s: %v", f.Name, err)
				}
				found[f.Name] = len(data)
			}
			for _, file := range []string{"stops.txt", "transfers.txt", "routes.txt"} {
				if found[file] == 0 {
					t.Errorf("gtfs zip has no %s", file)
				}
			}
			if len(found) != 3 {
				t.Errorf("gtfs zip holds %d files, want 3", len(found))
			}
			var stations []map[string]any
			rec, _ := c.ByKey("stations")
			if err := json.Unmarshal(rec.Body, &stations); err != nil || len(stations) < 400 {
				t.Errorf("stations: %d rows, err %v", len(stations), err)
			}
			var alerts struct {
				Entity []json.RawMessage `json:"entity"`
			}
			rec, _ = c.ByKey("alerts")
			if err := json.Unmarshal(rec.Body, &alerts); err != nil || len(alerts.Entity) == 0 {
				t.Errorf("alerts: %d entities, err %v", len(alerts.Entity), err)
			}
		})
	}
}

// B-partial is B with entities cut out of one feed and nothing else changed.
func TestPartialCorpus(t *testing.T) {
	b, err := library.Corpus("B")
	if err != nil {
		t.Fatal(err)
	}
	partial, err := library.Corpus("B-partial")
	if err != nil {
		t.Fatal(err)
	}
	if partial.CapturedAtMs != b.CapturedAtMs {
		t.Errorf("capture times differ: %d and %d", partial.CapturedAtMs, b.CapturedAtMs)
	}
	for _, url := range b.URLs() {
		full, _ := b.Lookup(url)
		cut, ok := partial.Lookup(url)
		if !ok {
			t.Errorf("B-partial lacks %s", full.Key)
			continue
		}
		if full.Key == "feed:1234567s" {
			if len(cut.Body) >= len(full.Body) || len(cut.Body) == 0 {
				t.Errorf("numbered feed: %d bytes in B-partial, %d in B: want fewer", len(cut.Body), len(full.Body))
			}
			continue
		}
		if !bytes.Equal(full.Body, cut.Body) || full.Status != cut.Status {
			t.Errorf("%s differs between B and B-partial", full.Key)
		}
	}
}

func TestTransport(t *testing.T) {
	a, err := library.Corpus("A")
	if err != nil {
		t.Fatal(err)
	}
	tr := &Transport{}
	client := &http.Client{Transport: tr}
	alerts, _ := a.ByKey("alerts")

	if _, err := client.Get(alerts.URL); err == nil {
		t.Error("a request before any corpus is active succeeded")
	}
	tr.Use(a)

	resp, err := client.Get(alerts.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(body, alerts.Body) || resp.Header.Get("Content-Type") != alerts.ContentType {
		t.Errorf("alerts: status %d, %d bytes, content type %q", resp.StatusCode, len(body), resp.Header.Get("Content-Type"))
	}

	// The percent-encoded slash is part of the URL: the decoded spelling is another, unknown, URL.
	feed, _ := a.ByKey("feed:l")
	if !strings.Contains(feed.URL, "nyct%2Fgtfs-l") {
		t.Fatalf("unexpected L feed URL %s", feed.URL)
	}
	if resp, err := client.Get(feed.URL); err != nil || resp.StatusCode != 200 {
		t.Errorf("L feed: %v", err)
	}
	if _, err := client.Get(strings.Replace(feed.URL, "%2F", "/", 1)); err == nil {
		t.Error("the L feed URL with a plain slash was answered")
	}
	if _, err := client.Get("https://example.invalid/not-recorded"); err == nil {
		t.Error("an unrecorded URL was answered")
	}
	if _, err := client.Post(alerts.URL, "text/plain", strings.NewReader("x")); err == nil {
		t.Error("a POST was answered")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, alerts.URL, nil)
	if _, err := client.Do(req); err == nil {
		t.Error("a request with a cancelled context was answered")
	}

	if got := tr.TakeRequests(); strings.Join(got, " ") != "alerts feed:l" {
		t.Errorf("answered requests = %v, want [alerts feed:l]", got)
	}
	if got := tr.TakeRequests(); len(got) != 0 {
		t.Errorf("requests not forgotten after TakeRequests: %v", got)
	}
	if got := tr.Unknown(); len(got) != 4 {
		t.Errorf("unknown requests = %q, want 4 (before corpus, plain slash, unrecorded URL, POST)", got)
	}

	// A fault corpus answers with the injected status.
	down, err := library.Corpus("C-feeds503")
	if err != nil {
		t.Fatal(err)
	}
	tr.Use(down)
	resp, err = client.Get(feed.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 503 || resp.Status != "503 Service Unavailable" {
		t.Errorf("C-feeds503 L feed: status %q", resp.Status)
	}
}
