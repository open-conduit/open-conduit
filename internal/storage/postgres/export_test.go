package postgres

// MapError is mapError, for the tests of how server errors map onto the
// contract's.
var MapError = mapError

// MaxOpenConns is the bound on s's pool.
func MaxOpenConns(s *Store) int { return s.db.Stats().MaxOpenConnections }
