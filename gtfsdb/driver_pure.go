//go:build purego

package gtfsdb

import (
	"database/sql/driver"
	"strconv"

	"modernc.org/sqlite"
)

const DriverName = "sqlite"

// connectionParams returns the modernc.org/sqlite DSN parameters that apply
// the connection settings, with a page cache of cacheKiB KiB.
func connectionParams(cacheKiB int) string {
	return "_pragma=foreign_keys(1)&_pragma=recursive_triggers(1)&_pragma=cache_size(" + strconv.Itoa(-cacheKiB) + ")&_pragma=busy_timeout(" + strconv.Itoa(connectionBusyTimeoutMs) + ")"
}

func newSQLiteConnector(dsn string) (driver.Connector, error) {
	return sqlite.NewConnector(dsn)
}

func wrapInstrumentedConn(conn driver.Conn, recorder DBQueryMetricsRecorder) driver.Conn {
	base := &instrumentedConn{conn: conn, recorder: recorder}
	return &instrumentedConnWithCapabilities{instrumentedConn: base}
}
