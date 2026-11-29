package storage

import (
	"errors"
	"fmt"
	"testing"

	mysql "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
)

// A deadlock victim on PostgreSQL or MySQL is a write conflict, as SQLite's
// busy errors are: the transaction can only run again from the start. Other
// lock errors are not: a MySQL lock wait timeout rolls back only the
// statement.
func TestIsWriteConflict(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"postgres deadlock", &pgconn.PgError{Code: "40P01"}, true},
		{"postgres deadlock, wrapped", fmt.Errorf("publish: %w", &pgconn.PgError{Code: "40P01"}), true},
		{"postgres serialization failure", &pgconn.PgError{Code: "40001"}, false},
		{"postgres lock not available", &pgconn.PgError{Code: "55P03"}, false},
		{"mysql deadlock", &mysql.MySQLError{Number: 1213}, true},
		{"mysql deadlock, wrapped", fmt.Errorf("publish: %w", &mysql.MySQLError{Number: 1213}), true},
		{"mysql lock wait timeout", &mysql.MySQLError{Number: 1205}, false},
		{"mysql duplicate key", &mysql.MySQLError{Number: 1062}, false},
		{"another error", errors.New("boom"), false},
		{"no error", nil, false},
	} {
		if got := IsWriteConflict(tc.err); got != tc.want {
			t.Errorf("%s: IsWriteConflict = %v; want %v", tc.name, got, tc.want)
		}
	}
}
