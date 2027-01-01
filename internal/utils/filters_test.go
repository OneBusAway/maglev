package utils

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/nulls"
)

func TestFilterAgencies(t *testing.T) {
	tests := []struct {
		name     string
		all      []gtfsdb.Agency
		present  map[string]bool
		expected int
	}{
		{
			name: "Filter with some agencies present",
			all: []gtfsdb.Agency{
				{ID: "agency1", Name: "Agency One", Url: "http://one.com", Timezone: "America/Los_Angeles"},
				{ID: "agency2", Name: "Agency Two", Url: "http://two.com", Timezone: "America/New_York"},
				{ID: "agency3", Name: "Agency Three", Url: "http://three.com", Timezone: "America/Chicago"},
			},
			present: map[string]bool{
				"agency1": true,
				"agency3": true,
			},
			expected: 2,
		},
		{
			name: "Filter with no agencies present",
			all: []gtfsdb.Agency{
				{ID: "agency1", Name: "Agency One", Url: "http://one.com", Timezone: "America/Los_Angeles"},
				{ID: "agency2", Name: "Agency Two", Url: "http://two.com", Timezone: "America/New_York"},
			},
			present:  map[string]bool{},
			expected: 0,
		},
		{
			name: "Filter with all agencies present",
			all: []gtfsdb.Agency{
				{ID: "agency1", Name: "Agency One", Url: "http://one.com", Timezone: "America/Los_Angeles"},
				{ID: "agency2", Name: "Agency Two", Url: "http://two.com", Timezone: "America/New_York"},
			},
			present: map[string]bool{
				"agency1": true,
				"agency2": true,
			},
			expected: 2,
		},
		{
			name:     "Empty agency list",
			all:      []gtfsdb.Agency{},
			present:  map[string]bool{"agency1": true},
			expected: 0,
		},
		{
			name: "Agencies with full details",
			all: []gtfsdb.Agency{
				{
					ID:       "agency1",
					Name:     "Agency One",
					Url:      "http://one.com",
					Timezone: "America/Los_Angeles",
					Lang:     nulls.String("en"),
					Phone:    nulls.String("555-1234"),
					Email:    nulls.String("info@one.com"),
					FareUrl:  nulls.String("http://one.com/fares"),
				},
			},
			present:  map[string]bool{"agency1": true},
			expected: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := FilterAgencies(tt.all, tt.present)
			assert.Equal(t, tt.expected, len(result))

			// Verify that returned agencies are correct
			for _, ref := range result {
				assert.True(t, tt.present[ref.ID])
			}
		})
	}
}

func TestFilterAgencies_VerifyFields(t *testing.T) {
	agencies := []gtfsdb.Agency{
		{
			ID:       "test_agency",
			Name:     "Test Agency",
			Url:      "http://test.com",
			Timezone: "America/Los_Angeles",
			Lang:     nulls.String("en"),
			Phone:    nulls.String("555-0000"),
			Email:    nulls.String("test@test.com"),
			FareUrl:  nulls.String("http://test.com/fares"),
		},
	}
	present := map[string]bool{"test_agency": true}

	result := FilterAgencies(agencies, present)

	require.Len(t, result, 1)
	ref := result[0]

	assert.Equal(t, "test_agency", ref.ID)
	assert.Equal(t, "Test Agency", ref.Name)
	assert.Equal(t, "http://test.com", ref.URL)
	assert.Equal(t, "America/Los_Angeles", ref.Timezone)
	assert.Equal(t, "en", ref.Lang)
	assert.Equal(t, "555-0000", ref.Phone)
	assert.Equal(t, "test@test.com", ref.Email)
	assert.Equal(t, "http://test.com/fares", ref.FareUrl)
}
