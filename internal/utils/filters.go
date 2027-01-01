package utils

import (
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
)

// FilterAgencies filters a list of agencies based on their presence in the provided map.
// It returns a slice of AgencyReference objects for the agencies that are present.
func FilterAgencies(all []gtfsdb.Agency, present map[string]bool) []models.AgencyReference {
	var refs []models.AgencyReference
	for _, a := range all {
		if present[a.ID] {
			refs = append(refs, models.AgencyReferenceFromDatabase(&a))
		}
	}
	return refs
}
