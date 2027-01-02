package gtfsdb

import "context"

type mergedAgencyBlocksKey struct{}

// WithMergedAgencyBlocks returns a context under which every trip sharing a
// block_id counts as one block, whichever agency runs it. trips-for-route and
// trips-for-location use it because they follow a bus from one agency's trip to
// the next agency's trip. Without it a block belongs to one agency, as in Java.
func WithMergedAgencyBlocks(ctx context.Context) context.Context {
	return context.WithValue(ctx, mergedAgencyBlocksKey{}, true)
}

// MergesAgencyBlocks reports whether ctx carries WithMergedAgencyBlocks.
func MergesAgencyBlocks(ctx context.Context) bool {
	merged, _ := ctx.Value(mergedAgencyBlocksKey{}).(bool)
	return merged
}

// TripsInBlockOf returns the rows in the same block as tripID, or none when
// tripID is not among them. GetTripsByBlockID matches on block_id alone, so its
// rows can hold several agencies' blocks. Under WithMergedAgencyBlocks they are
// one block, and all rows are returned. rows is not modified.
func TripsInBlockOf(ctx context.Context, rows []GetTripsByBlockIDRow, tripID string) []GetTripsByBlockIDRow {
	if MergesAgencyBlocks(ctx) {
		return rows
	}
	for _, target := range rows {
		if target.ID != tripID {
			continue
		}
		block := make([]GetTripsByBlockIDRow, 0, len(rows))
		for _, row := range rows {
			if row.AgencyID == target.AgencyID {
				block = append(block, row)
			}
		}
		return block
	}
	return nil
}
