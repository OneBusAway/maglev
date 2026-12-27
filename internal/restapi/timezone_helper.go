package restapi

import (
	"fmt"
	"sync"
	"time"
)

// agencyLocationCache memoizes time.LoadLocation results. Timezones come from
// the static agency table, so they rarely change and loading zoneinfo on every
// request is pure overhead.
var agencyLocationCache sync.Map // timezone string -> *time.Location

func loadAgencyLocation(agencyID, timezone string) (*time.Location, error) {
	if cached, ok := agencyLocationCache.Load(timezone); ok {
		return cached.(*time.Location), nil
	}
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		return nil, fmt.Errorf("invalid timezone for agency %q: %w", agencyID, err)
	}
	agencyLocationCache.Store(timezone, loc)
	return loc, nil
}
