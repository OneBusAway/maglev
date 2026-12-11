//go:build !purego

package gtfsdb

import (
	"database/sql/driver"
	"strconv"

	"github.com/mattn/go-sqlite3"
)

const DriverName = "sqlite3"

// connectionParams returns the mattn/go-sqlite3 DSN parameters that apply the
// connection settings, with a page cache of cacheKiB KiB.
func connectionParams(cacheKiB int) string {
	return "_foreign_keys=on&_recursive_triggers=on&_cache_size=" + strconv.Itoa(-cacheKiB) + "&_busy_timeout=" + strconv.Itoa(connectionBusyTimeoutMs)
}

func newSQLiteConnector(dsn string) (driver.Connector, error) {
	return &dsnConnector{driver: &sqlite3.SQLiteDriver{}, dsn: dsn}, nil
}

func wrapInstrumentedConn(conn driver.Conn, recorder DBQueryMetricsRecorder) driver.Conn {
	base := &instrumentedConn{conn: conn, recorder: recorder}
	return &instrumentedConnWithCapabilities{instrumentedConn: base}
}
