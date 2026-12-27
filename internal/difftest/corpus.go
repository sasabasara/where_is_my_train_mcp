package difftest

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Recorded is one upstream answer in a corpus.
type Recorded struct {
	// Key is the short name the oracle uses for the URL ("feed:ace", "alerts", "gtfs", ...).
	Key         string
	URL         string
	Status      int
	ContentType string
	Body        []byte
}

// Corpus is everything the server reads from upstream, as recorded at one instant (or derived
// from such a recording by injecting a fault). See testdata/corpus/<name>/meta.json.
type Corpus struct {
	Name string
	// CapturedAtMs is the capture time in Unix milliseconds: the fake clock starts here.
	CapturedAtMs int64
	// Derived says how a fault corpus differs from the recording it was made from; empty for recordings.
	Derived   string
	responses map[string]*Recorded
}

// CapturedAt is the capture time.
func (c *Corpus) CapturedAt() time.Time { return time.UnixMilli(c.CapturedAtMs) }

// Lookup returns the recorded answer for an exact URL.
func (c *Corpus) Lookup(url string) (*Recorded, bool) {
	r, ok := c.responses[url]
	return r, ok
}

// ByKey returns the recorded answer by its short name, e.g. "feed:1234567s".
func (c *Corpus) ByKey(key string) (*Recorded, bool) {
	for _, r := range c.responses {
		if r.Key == key {
			return r, true
		}
	}
	return nil, false
}

// URLs lists the recorded URLs, sorted.
func (c *Corpus) URLs() []string {
	urls := make([]string, 0, len(c.responses))
	for u := range c.responses {
		urls = append(urls, u)
	}
	sort.Strings(urls)
	return urls
}

type metaFile struct {
	Name       string `json:"name"`
	CapturedAt int64  `json:"capturedAt"`
	Derived    *struct {
		From string `json:"from"`
		How  string `json:"how"`
	} `json:"derived"`
	Responses map[string]struct {
		Key         string  `json:"key"`
		File        string  `json:"file"`
		Encoding    string  `json:"encoding"`
		Status      int     `json:"status"`
		ContentType *string `json:"contentType"`
	} `json:"responses"`
}

// Library loads corpora by name from a directory (testdata/corpus). Derived corpora point at the
// files of the recording they were made from, so file contents are shared. Safe for concurrent use.
type Library struct {
	root    string
	mu      sync.Mutex
	corpora map[string]*Corpus
	files   map[string][]byte
}

// NewLibrary returns a library over root, which holds one directory per corpus.
func NewLibrary(root string) *Library {
	return &Library{root: root, corpora: map[string]*Corpus{}, files: map[string][]byte{}}
}

// Names lists the corpora found under the library's root, sorted.
func (l *Library) Names() ([]string, error) {
	entries, err := os.ReadDir(l.root)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(l.root, e.Name(), "meta.json")); err == nil {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// Corpus loads (once) and returns the corpus with the given name.
func (l *Library) Corpus(name string) (*Corpus, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if c, ok := l.corpora[name]; ok {
		return c, nil
	}
	dir := filepath.Join(l.root, name)
	raw, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return nil, fmt.Errorf("corpus %q: %w", name, err)
	}
	var meta metaFile
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, fmt.Errorf("corpus %q: meta.json: %w", name, err)
	}
	if meta.CapturedAt <= 0 || len(meta.Responses) == 0 {
		return nil, fmt.Errorf("corpus %q: meta.json has no capture time or no responses", name)
	}
	c := &Corpus{Name: name, CapturedAtMs: meta.CapturedAt, responses: map[string]*Recorded{}}
	if meta.Derived != nil {
		c.Derived = meta.Derived.How
	}
	for url, r := range meta.Responses {
		body, err := l.file(filepath.Join(dir, filepath.FromSlash(r.File)), r.Encoding)
		if err != nil {
			return nil, fmt.Errorf("corpus %q: %s: %w", name, r.Key, err)
		}
		rec := &Recorded{Key: r.Key, URL: url, Status: r.Status, Body: body}
		if r.ContentType != nil {
			rec.ContentType = *r.ContentType
		}
		c.responses[url] = rec
	}
	l.corpora[name] = c
	return c, nil
}

func (l *Library) file(path, encoding string) ([]byte, error) {
	path = filepath.Clean(path)
	cacheKey := encoding + "\x00" + path
	if b, ok := l.files[cacheKey]; ok {
		return b, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	switch encoding {
	case "gzip":
		if b, err = gunzip(b); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	case "identity", "":
	default:
		return nil, fmt.Errorf("%s: unknown encoding %q", path, encoding)
	}
	l.files[cacheKey] = b
	return b, nil
}

func gunzip(b []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(zr)
}
