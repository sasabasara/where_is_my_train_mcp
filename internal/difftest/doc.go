// Package difftest is the differential test rig of the server. It replays recorded MTA data and a
// script of tool calls into the Go tool handlers, with a fake clock, and compares every answer byte
// for byte with what the reference server answered to the same script on the same data at the same
// (fake) time.
//
// The reference server is the previous TypeScript implementation of this server.
//
// # Pieces
//
// A corpus (testdata/corpus/<name>) is everything the server reads from upstream, recorded at one
// instant: the eight GTFS-realtime feeds, the alerts, outage and equipment JSON, the station list
// and the static GTFS zip (cut down to the three files the server uses), with a meta.json. Fault
// corpora are derived from recordings: the same files with one answer changed. One corpus is
// synthetic and says so in its meta.json: A-express, where every third 6, 7 and F trip is
// relabelled 6X, 7X and FX, because express trains only run on weekday rush hours.
//
// A script (testdata/scripts/<name>.jsonl[.gz]) is a list of steps: make a corpus the active one,
// advance the clock, call a tool, compare the logs. main-A and main-B are generated from the
// corpus's own data (about 13,000 calls each, every tool and argument) and express is generated
// the same way around the express routes; the others are hand-made scenarios for what a frozen
// clock cannot show: cache expiry, the feed drop protection, upstream faults, long idle periods.
//
// The expected answers (testdata/expected/<name>.jsonl.gz) come from the reference server's tool
// handlers themselves, run with fetch, Date and the timers faked. That run is what comments and
// messages in this package call the oracle.
//
// The audit files (testdata/audit/<corpus>.json.gz) list what the raw feeds of a corpus predict at
// every station, worked out without any server code; see audit_test.go.
//
// # Running
//
//	go test ./internal/difftest                           the rig's own tests, and TestCorpus
//	go test ./internal/difftest -run 'TestCorpus/main-A'  one script
//	DIFFTEST_GROUP=1 go test ./internal/difftest -run TestCorpus/main-A      mismatches by cause
//	DIFFTEST_TOOL=find_station DIFFTEST_MAX=5 go test ./internal/difftest -run TestCorpus/main-A
//	DIFFTEST_SHOW=main-A:1234 go test ./internal/difftest -run TestShowStep -v   one call in full
//
// TestCorpus runs the Go handlers that newCaller (wire_test.go) builds; OptionsFromEnv lists the
// DIFFTEST_* variables. TestReplay runs the same scripts against a stand-in that replays the
// expected answers, which checks the rig and its data without any Go handler.
//
// # Origin of the data
//
// The recorded inputs are fixed: the corpora, the scripts and the audit files belong together and
// cannot be regenerated. They were recorded from the MTA's endpoints, and generated from those
// recordings, with programs that are no longer in the repository (they are in git history at commit
// c9a6b19). None of them should be edited by hand.
//
// The expected answers started as the reference server's, from the same time. They are now
// maintained from the Go server: after an intended change of behaviour,
//
//	DIFFTEST_UPDATE=1 go test -count=1 -v ./internal/difftest -run TestCorpus
//
// replaces the answers that differ, and only those, and lists how many per script and tool. What
// was requested upstream and logged is never updated: a script where that differs fails, and its
// file is left alone. Every update must be reviewed as a diff of the unzipped files before it is
// committed.
package difftest
