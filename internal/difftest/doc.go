// Package difftest is the differential test rig of the server. It replays recorded MTA data and a
// script of tool calls into the Go tool handlers, with a fake clock, and compares every answer byte
// for byte with what the reference server answered to the same script on the same data at the same
// (fake) time.
//
// The reference server is the previous TypeScript implementation of this server, last present at
// commit c9a6b19.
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
// handlers themselves, run by oracle/run.mjs with fetch, Date and the timers faked. They are only as
// current as the last run of oracle/build.mjs.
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
// # Regenerating (needs Node and the repository's node_modules; the Go tests need neither)
//
//	node internal/difftest/oracle/record.mjs NAME     record a corpus now into testdata/corpus/NAME
//	node internal/difftest/oracle/build.mjs           derive fault corpora, generate scripts, run the
//	                                                  oracle twice per script (must be identical),
//	                                                  write testdata/expected
//	node internal/difftest/oracle/stats.mjs SCRIPT EXPECTED [--tags]   what a script exercised
//
// A new recording becomes a generated script by adding its name to MAIN in oracle/build.mjs.
//
// The recording and build scripts no longer work at HEAD: they need the reference server and its
// npm dependencies, which have been removed from the repository. Re-recording requires checking out
// commit c9a6b19, the last one that contains them.
package difftest
