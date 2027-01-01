package gtfsdb

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/nulls"
)

func fareTestFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"agency_1,First Transit,http://example.com,America/Los_Angeles\n" +
			"agency_2,Second Transit,http://example.org,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_type\n" +
			"route_1,agency_1,3\n" +
			"route_2,agency_2,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"service_1,1,1,1,1,1,0,0,20240101,20251231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"stop_1,First Stop,37.7749,-122.4194\n" +
			"stop_2,Second Stop,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id\n" +
			"route_1,service_1,trip_1\n" +
			"route_2,service_1,trip_2\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"trip_1,06:00:00,06:00:00,stop_1,1\n" +
			"trip_1,06:10:00,06:10:00,stop_2,2\n" +
			"trip_2,07:00:00,07:00:00,stop_2,1\n" +
			"trip_2,07:10:00,07:10:00,stop_1,2\n",
	}
}

func importFareTestFeed(t *testing.T, files map[string]string) *Client {
	t.Helper()
	parsed, err := ParseGtfsData(zipFiles(t, files), "fare-test")
	require.NoError(t, err)

	client := newTestClient(t)
	_, err = client.StoreGtfsData(t.Context(), parsed)
	require.NoError(t, err)
	return client
}

type fareAttributeRow struct {
	FareID           string
	AgencyID         sql.NullString
	PriceUnits       int64
	PriceScale       int64
	CurrencyType     string
	PaymentMethod    int64
	Transfers        sql.NullInt64
	TransferDuration sql.NullInt64
}

type fareRuleRow struct {
	FareID        string
	RouteID       sql.NullString
	OriginID      sql.NullString
	DestinationID sql.NullString
	ContainsID    sql.NullString
}

func queryFareAttributeRows(t *testing.T, client *Client) []fareAttributeRow {
	t.Helper()
	rows, err := client.DB.QueryContext(context.Background(), `
		SELECT fare_id, agency_id, price_units, price_scale, currency_type,
		       payment_method, transfers, transfer_duration
		FROM fare_attributes
		ORDER BY fare_id`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	var result []fareAttributeRow
	for rows.Next() {
		var row fareAttributeRow
		require.NoError(t, rows.Scan(
			&row.FareID, &row.AgencyID, &row.PriceUnits, &row.PriceScale,
			&row.CurrencyType, &row.PaymentMethod, &row.Transfers, &row.TransferDuration,
		))
		result = append(result, row)
	}
	require.NoError(t, rows.Err())
	return result
}

func queryFareRuleRows(t *testing.T, client *Client) []fareRuleRow {
	t.Helper()
	rows, err := client.DB.QueryContext(context.Background(), `
		SELECT fare_id, route_id, origin_id, destination_id, contains_id
		FROM fare_rules`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	var result []fareRuleRow
	for rows.Next() {
		var row fareRuleRow
		require.NoError(t, rows.Scan(
			&row.FareID, &row.RouteID, &row.OriginID, &row.DestinationID, &row.ContainsID,
		))
		result = append(result, row)
	}
	require.NoError(t, rows.Err())
	return result
}

func TestImportFaresV1(t *testing.T) {
	files := fareTestFiles()
	files["fare_attributes.txt"] = "fare_id,price,currency_type,payment_method,transfers,agency_id,transfer_duration\n" +
		"fare_explicit,2.5,USD,0,,agency_1,\n" +
		"fare_zone,3.00,USD,1,0,agency_2,7200\n" +
		"fare_ambiguous,1.25,USD,0,,,\n"
	files["fare_rules.txt"] = "fare_id,route_id,origin_id,destination_id,contains_id\n" +
		"fare_explicit,route_1,,,\n" +
		"fare_explicit,,zone_a,zone_b,\n" +
		"fare_explicit,,,zone_a,zone_contains\n" +
		"fare_zone,route_2,zone_a,,zone_c\n" +
		"fare_ambiguous,,zone_b,zone_c,\n"

	client := importFareTestFeed(t, files)

	attributes := queryFareAttributeRows(t, client)
	require.Equal(t, []fareAttributeRow{
		{
			FareID:           "fare_ambiguous",
			PriceUnits:       125,
			PriceScale:       2,
			CurrencyType:     "USD",
			PaymentMethod:    0,
			Transfers:        sql.NullInt64{},
			TransferDuration: sql.NullInt64{},
		},
		{
			FareID:           "fare_explicit",
			AgencyID:         nulls.NonEmptyString("agency_1"),
			PriceUnits:       25,
			PriceScale:       1,
			CurrencyType:     "USD",
			PaymentMethod:    0,
			Transfers:        sql.NullInt64{},
			TransferDuration: sql.NullInt64{},
		},
		{
			FareID:           "fare_zone",
			AgencyID:         nulls.NonEmptyString("agency_2"),
			PriceUnits:       300,
			PriceScale:       2,
			CurrencyType:     "USD",
			PaymentMethod:    1,
			Transfers:        sql.NullInt64{Int64: 0, Valid: true},
			TransferDuration: sql.NullInt64{Int64: 7200, Valid: true},
		},
	}, attributes)

	rules := queryFareRuleRows(t, client)
	assert.ElementsMatch(t, []fareRuleRow{
		{FareID: "fare_explicit", RouteID: nulls.NonEmptyString("route_1")},
		{
			FareID:        "fare_explicit",
			OriginID:      nulls.NonEmptyString("zone_a"),
			DestinationID: nulls.NonEmptyString("zone_b"),
		},
		{
			FareID:        "fare_explicit",
			DestinationID: nulls.NonEmptyString("zone_a"),
			ContainsID:    nulls.NonEmptyString("zone_contains"),
		},
		{
			FareID:     "fare_zone",
			RouteID:    nulls.NonEmptyString("route_2"),
			OriginID:   nulls.NonEmptyString("zone_a"),
			ContainsID: nulls.NonEmptyString("zone_c"),
		},
		{
			FareID:        "fare_ambiguous",
			OriginID:      nulls.NonEmptyString("zone_b"),
			DestinationID: nulls.NonEmptyString("zone_c"),
		},
	}, rules)

	counts, err := client.TableCounts()
	require.NoError(t, err)
	assert.Equal(t, 3, counts["fare_attributes"])
	assert.Equal(t, 5, counts["fare_rules"])
}

func TestImportFaresV1_NoFareFiles(t *testing.T) {
	client := importFareTestFeed(t, fareTestFiles())

	assert.Empty(t, queryFareAttributeRows(t, client))
	assert.Empty(t, queryFareRuleRows(t, client))

	counts, err := client.TableCounts()
	require.NoError(t, err)
	assert.Contains(t, counts, "fare_attributes")
	assert.Contains(t, counts, "fare_rules")
	assert.Equal(t, 0, counts["fare_attributes"])
	assert.Equal(t, 0, counts["fare_rules"])
}

func TestImportFaresV1_ReimportClearsOldFares(t *testing.T) {
	files := fareTestFiles()
	files["fare_attributes.txt"] = "fare_id,price,currency_type,payment_method,transfers,agency_id,transfer_duration\n" +
		"old_fare,2.00,USD,0,1,agency_1,600\n"
	files["fare_rules.txt"] = "fare_id,route_id,origin_id,destination_id,contains_id\n" +
		"old_fare,route_1,,,\n"

	parsedFirst, err := ParseGtfsData(zipFiles(t, files), "fare-test")
	require.NoError(t, err)
	client := newTestClient(t)
	_, err = client.StoreGtfsData(t.Context(), parsedFirst)
	require.NoError(t, err)
	require.Len(t, queryFareAttributeRows(t, client), 1)

	updated := fareTestFiles()
	updated["fare_attributes.txt"] = "fare_id,price,currency_type,payment_method,transfers,agency_id,transfer_duration\n" +
		"new_fare,4.50,USD,1,,agency_2,900\n"
	updated["fare_rules.txt"] = "fare_id,route_id,origin_id,destination_id,contains_id\n" +
		"new_fare,route_2,,,zone_new\n"

	parsedSecond, err := ParseGtfsData(zipFiles(t, updated), "fare-test")
	require.NoError(t, err)
	_, err = client.StoreGtfsData(t.Context(), parsedSecond)
	require.NoError(t, err)

	assert.Equal(t, []fareAttributeRow{{
		FareID:           "new_fare",
		AgencyID:         nulls.NonEmptyString("agency_2"),
		PriceUnits:       450,
		PriceScale:       2,
		CurrencyType:     "USD",
		PaymentMethod:    1,
		Transfers:        sql.NullInt64{},
		TransferDuration: sql.NullInt64{Int64: 900, Valid: true},
	}}, queryFareAttributeRows(t, client))
	assert.ElementsMatch(t, []fareRuleRow{{
		FareID:     "new_fare",
		RouteID:    nulls.NonEmptyString("route_2"),
		ContainsID: nulls.NonEmptyString("zone_new"),
	}}, queryFareRuleRows(t, client))
}
