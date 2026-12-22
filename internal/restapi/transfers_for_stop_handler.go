package restapi

import (
	"database/sql"
	"net/http"
	"slices"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/utils"
)

// transfersForStopHandler lists the transfers.txt rules that leave from or
// arrive at a stop. It is a Maglev extension: the OneBusAway API has no
// transfers endpoint.
func (api *RestAPI) transfersForStopHandler(w http.ResponseWriter, r *http.Request) {
	agencyID, stopID, ok := api.extractAndValidateAgencyCodeID(w, r)
	if !ok {
		return
	}

	ctx := r.Context()
	queries := api.GtfsManager.GtfsDB.Queries

	if _, err := queries.GetAgency(ctx, agencyID); err != nil {
		api.dbErrorResponse(w, r, err)
		return
	}
	if _, err := queries.GetStop(ctx, stopID); err != nil {
		api.dbErrorResponse(w, r, err)
		return
	}
	// As in stop/{id}, a stop served by routes is only found under the
	// namespace of an agency that serves it.
	routes, err := queries.GetRoutesForStop(ctx, stopID)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}
	servedByAgency := slices.ContainsFunc(routes, func(route gtfsdb.GetRoutesForStopRow) bool {
		return route.AgencyID == agencyID
	})
	if len(routes) > 0 && !servedByAgency {
		api.sendNotFound(w, r)
		return
	}

	rows, err := queries.GetTransfersForStop(ctx, nulls.String(stopID))
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	transfers := make([]models.Transfer, 0, len(rows))
	for _, row := range rows {
		transfers = append(transfers, transferModel(row, agencyID))
	}

	api.sendResponse(w, r, models.NewListResponse(transfers, *models.NewEmptyReferences(), false, api.Clock))
}

// transferModel combines a transfer's IDs with their agency. Stops take the
// requested agency, as in the stop endpoints; routes and trips take their
// route's agency, falling back to the requested one.
func transferModel(row gtfsdb.GetTransfersForStopRow, agencyID string) models.Transfer {
	combine := func(id, idAgencyID sql.NullString) string {
		if !id.Valid {
			return ""
		}
		return utils.FormCombinedID(nulls.StringOrDefault(idAgencyID, agencyID), id.String)
	}
	stopAgency := nulls.String(agencyID)

	transfer := models.Transfer{
		FromStopID:   combine(row.FromStopID, stopAgency),
		ToStopID:     combine(row.ToStopID, stopAgency),
		FromRouteID:  combine(row.FromRouteID, row.FromRouteAgencyID),
		ToRouteID:    combine(row.ToRouteID, row.ToRouteAgencyID),
		FromTripID:   combine(row.FromTripID, row.FromTripAgencyID),
		ToTripID:     combine(row.ToTripID, row.ToTripAgencyID),
		TransferType: int(row.TransferType),
	}
	if row.MinTransferTime.Valid {
		transfer.MinTransferTime = &row.MinTransferTime.Int64
	}
	return transfer
}
