package models

type VehicleStatus struct {
	VehicleID              string      `json:"vehicleId"`
	LastLocationUpdateTime ModelTime   `json:"lastLocationUpdateTime"`
	LastUpdateTime         ModelTime   `json:"lastUpdateTime"`
	Location               *Location   `json:"location"`
	TripID                 string      `json:"tripId,omitempty"`
	TripStatus             *TripStatus `json:"tripStatus,omitempty"`
	OccupancyCapacity      int         `json:"occupancyCapacity"`
	OccupancyCount         int         `json:"occupancyCount"`
	OccupancyStatus        string      `json:"occupancyStatus,omitempty"`
	Status                 string      `json:"status,omitempty"`
	Phase                  string      `json:"phase,omitempty"`
}

type Location struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

// NewVehicleStatus returns a VehicleStatus with its defaults set.
// OccupancyCapacity and OccupancyCount are -1, matching Java's
// BeanFactoryV2 when no occupancy data is available.
func NewVehicleStatus() VehicleStatus {
	return VehicleStatus{
		OccupancyCapacity: -1,
		OccupancyCount:    -1,
	}
}
