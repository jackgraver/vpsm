// Command j-mon shows metrics and logs from your servers.
//
// It pulls both from the j-mon-agent on each server over SSH, keeps the
// metrics in SQLite, and can also receive OpenTelemetry metrics over HTTP.
//
// This file is just the entry point. All real work happens in startup.Run
// and the packages it wires together; keep main itself minimal.
package main

import "j-mon/internal/startup"

func main() {
	startup.Run()
}
