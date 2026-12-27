//go:build race

package memory

import "time"

// modernc's SQLite VM itself is race-instrumented. Keep the semantic assertions
// enabled, but measure the release performance bound in the non-race test.
const graphScaleCIBudget = 15 * time.Second
