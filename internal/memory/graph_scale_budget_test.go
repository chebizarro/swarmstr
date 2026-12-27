//go:build !race

package memory

import "time"

const graphScaleCIBudget = 1200 * time.Millisecond
