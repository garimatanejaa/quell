package store

// modernc.org/sqlite is a pure-Go SQLite, so Quell builds without cgo and
// cross-compiles easily. It registers itself as "sqlite".
import _ "modernc.org/sqlite"

const driverName = "sqlite"
