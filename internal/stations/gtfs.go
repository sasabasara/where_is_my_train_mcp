package stations

// Port of src/services/gtfsManager.ts.

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"whereismytrain/internal/env"
)

// Static subway GTFS. Only stops.txt, transfers.txt and routes.txt are used (station
// names/locations, transfer links, line names/colors); they are identical in the 20MB
// "supplemented" feed, so we use the 5.6MB regular feed and refresh it rarely.
const (
	gtfsURL             = "https://rrgtfsfeeds.s3.amazonaws.com/gtfs_subway.zip"
	gtfsCacheDurationMs = 7 * 24 * 60 * 60 * 1000
	gtfsDownloadTimeout = 60 * time.Second
)

var requiredFiles = []string{"stops.txt", "transfers.txt", "routes.txt"}

// gtfsData is what GTFSManager.getGTFSData resolves to, with the two facts
// about stops.txt that typed rows cannot show: whether it has a stop_id and a
// stop_name column at all (without them the TypeScript rows hold undefined).
type gtfsData struct {
	stops     []Stop
	transfers []Transfer
	routes    []Route

	noStopID   bool
	noStopName bool
}

// gtfsManager is the GTFSManager class: the on-disk cache of the static GTFS
// files in <CacheDir>/gtfs_regular, with a .timestamp file next to them.
type gtfsManager struct {
	env *env.Env
}

func (m gtfsManager) cacheDir() string { return filepath.Join(m.env.CacheDir, "gtfs_regular") }

// getGTFSData returns stops, transfers and routes from the local cache,
// downloading first if the cache is missing or older than a week.
func (m gtfsManager) getGTFSData(ctx context.Context) (*gtfsData, error) {
	if !m.isCacheValid() {
		if err := m.downloadAndExtract(ctx); err != nil {
			return nil, err
		}
	}
	return m.loadCachedData()
}

func (m gtfsManager) isCacheValid() bool {
	text, err := os.ReadFile(filepath.Join(m.cacheDir(), ".timestamp"))
	if err != nil {
		return false
	}
	// parseInt gives NaN for a .timestamp without a number, and NaN fails the
	// age test below, so such a cache counts as fresh (as in the TypeScript).
	timestamp := parseInt(decodeUTF8(text))
	if float64(m.env.NowMs())-timestamp >= gtfsCacheDurationMs {
		return false
	}

	for _, file := range requiredFiles {
		if _, err := os.Stat(filepath.Join(m.cacheDir(), file)); err != nil {
			return false
		}
	}
	return true
}

func (m gtfsManager) downloadAndExtract(ctx context.Context) (err error) {
	dir := m.cacheDir()
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return err
	}
	zipPath := filepath.Join(dir, "gtfs.zip")
	defer os.Remove(zipPath)

	ctx, cancel := context.WithTimeout(ctx, gtfsDownloadTimeout)
	defer cancel()
	if err := m.download(ctx, zipPath); err != nil {
		return err
	}

	// Extract to temp names, then rename, so a failed extract never leaves half-written files
	if err := extractRequiredFiles(zipPath, dir); err != nil {
		return err
	}
	for _, file := range requiredFiles {
		if err := os.Rename(filepath.Join(dir, file+".tmp"), filepath.Join(dir, file)); err != nil {
			return err
		}
	}

	return os.WriteFile(filepath.Join(dir, ".timestamp"), []byte(strconv.FormatInt(m.env.NowMs(), 10)), 0o666)
}

// download saves the GTFS zip at zipPath.
func (m gtfsManager) download(ctx context.Context, zipPath string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gtfsURL, nil)
	if err != nil {
		return err
	}
	res, err := m.env.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if !responseOK(res) || nullBodyStatus(res.StatusCode) {
		return httpStatusError(res)
	}

	file, err := os.Create(zipPath)
	if err != nil {
		return err
	}
	if _, err := io.Copy(file, res.Body); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

// responseOK is Response.ok: a status from 200 to 299.
func responseOK(res *http.Response) bool { return res.StatusCode >= 200 && res.StatusCode <= 299 }

// nullBodyStatus reports the statuses for which fetch gives a response
// without a body (res.body is null).
func nullBodyStatus(status int) bool { return status == 204 || status == 205 }

// httpStatusError is new Error(`HTTP ${res.status}: ${res.statusText}`).
func httpStatusError(res *http.Response) error {
	statusText := strings.TrimPrefix(res.Status, strconv.Itoa(res.StatusCode))
	return fmt.Errorf("HTTP %d: %s", res.StatusCode, strings.TrimPrefix(statusText, " "))
}

// Entry names that node-stream-zip refuses when it opens an archive.
var maliciousEntryName = regexp.MustCompile(`\\|^\w+:|^/|(^|/)\.\.(/|$)`)

// extractRequiredFiles writes each required file of the zip to <name>.tmp in dir.
//
// It behaves like node-stream-zip's extract(name, path), which the TypeScript
// uses: an archive with a path-escaping entry name is refused as a whole; when
// a name occurs twice the last entry counts; and a name that is not in the
// archive is not an error here — nothing is written, and the rename that
// follows fails.
func extractRequiredFiles(zipPath, dir string) error {
	archive, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer archive.Close()

	entries := map[string]*zip.File{}
	for _, entry := range archive.File {
		if maliciousEntryName.MatchString(entry.Name) {
			return errors.New("Malicious entry: " + entry.Name)
		}
		entries[entry.Name] = entry
	}

	for _, name := range requiredFiles {
		entry, ok := entries[name]
		if !ok {
			continue
		}
		if err := extractEntry(entry, filepath.Join(dir, name+".tmp")); err != nil {
			return err
		}
	}
	return nil
}

func extractEntry(entry *zip.File, outPath string) error {
	in, err := entry.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(outPath)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil { // also checks the entry's CRC-32
		out.Close()
		return err
	}
	return out.Close()
}

func (m gtfsManager) loadCachedData() (*gtfsData, error) {
	tables := make([]csvTable, len(requiredFiles))
	for i, file := range requiredFiles {
		content, err := os.ReadFile(filepath.Join(m.cacheDir(), file))
		if err != nil {
			return nil, err
		}
		tables[i] = parseCSVTable(decodeUTF8(content))
	}
	data := &gtfsData{
		stops:     stopsFromTable(tables[0]),
		transfers: transfersFromTable(tables[1]),
		routes:    routesFromTable(tables[2]),
	}
	data.noStopID = tables[0].column("stop_id") < 0
	data.noStopName = tables[0].column("stop_name") < 0
	return data, nil
}

func stopsFromTable(table csvTable) []Stop {
	id, name := table.column("stop_id"), table.column("stop_name")
	lat, lon := table.column("stop_lat"), table.column("stop_lon")
	locationType, parent := table.column("location_type"), table.column("parent_station")
	stops := make([]Stop, len(table.rows))
	for i, values := range table.rows {
		stops[i] = Stop{
			StopID:        valueAt(values, id),
			StopName:      valueAt(values, name),
			StopLat:       valueAt(values, lat),
			StopLon:       valueAt(values, lon),
			LocationType:  valueAt(values, locationType),
			ParentStation: valueAt(values, parent),
		}
	}
	return stops
}

func transfersFromTable(table csvTable) []Transfer {
	from, to := table.column("from_stop_id"), table.column("to_stop_id")
	transfers := make([]Transfer, len(table.rows))
	for i, values := range table.rows {
		transfers[i] = Transfer{FromStopID: valueAt(values, from), ToStopID: valueAt(values, to)}
	}
	return transfers
}

func routesFromTable(table csvTable) []Route {
	id, shortName, longName := table.column("route_id"), table.column("route_short_name"), table.column("route_long_name")
	desc, color, textColor := table.column("route_desc"), table.column("route_color"), table.column("route_text_color")
	routes := make([]Route, len(table.rows))
	for i, values := range table.rows {
		routes[i] = Route{
			RouteID:        valueAt(values, id),
			RouteShortName: valueAt(values, shortName),
			RouteLongName:  valueAt(values, longName),
			RouteDesc:      valueAt(values, desc),
			RouteColor:     valueAt(values, color),
			RouteTextColor: valueAt(values, textColor),
		}
	}
	return routes
}
