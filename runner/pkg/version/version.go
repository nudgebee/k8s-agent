// Package version exposes linker-stamped build metadata (version, commit,
// build time) used by the agent's /healthz, /metrics, and WS greeting.
package version

import "os"

var (
	Version   = "dev"
	Commit    = "unknown"
	BuildTime = "unknown"
)

// ProtocolVersion names what this binary can do, for a server deciding whether
// to send a Job that older agents would misread. It is compiled in because
// CurrentVersion follows the chart: an upgrade that keeps the old image reports
// the new version from the old binary. Bump it when a server needs to tell the
// difference.
//
//	2: JobSpec resources and node_selector
//	3: JobSpec egress_to
const ProtocolVersion = "3"

// CurrentVersion returns the user-facing agent version. Prefers the
// `RUNNER_VERSION` env var (set by the Helm chart to `.Chart.AppVersion`,
// e.g. `0.0.124`) over the build-time `Version` ldflag (e.g.
// `2026-05-13T08-48-09_1c6d54c…`).
//
// The chart version is what the UI's Agent Health panel and the
// "your agent version is out of date" comparison expect. The build
// SHA is still useful for debugging and is exposed via the startup
// banner + the `Commit` / `BuildTime` package vars.
func CurrentVersion() string {
	if v := os.Getenv("RUNNER_VERSION"); v != "" {
		return v
	}
	return Version
}
