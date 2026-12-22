package models

// Transfer is one transfers.txt rule. Stop, route and trip IDs are combined
// with their agency, and are empty when the rule leaves them unset.
type Transfer struct {
	FromStopID   string `json:"fromStopId,omitempty"`
	ToStopID     string `json:"toStopId,omitempty"`
	FromRouteID  string `json:"fromRouteId,omitempty"`
	ToRouteID    string `json:"toRouteId,omitempty"`
	FromTripID   string `json:"fromTripId,omitempty"`
	ToTripID     string `json:"toTripId,omitempty"`
	TransferType int    `json:"transferType"`
	// MinTransferTime is in seconds. It is nil when the feed gives none, which
	// differs from a minimum of zero.
	MinTransferTime *int64 `json:"minTransferTime,omitempty"`
}
