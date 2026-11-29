package storage

import "testing"

func TestRebind(t *testing.T) {
	q := `UPDATE t SET a = ? WHERE b = ? AND c IS NOT NULL`
	for _, tc := range []struct {
		name string
		s    Storage
		want string
	}{
		{"sqlite", &SQLiteStorage{driver: &SQLiteDriver{}}, q},
		{"postgres", &PostgresStorage{driver: &PostgresDriver{}}, `UPDATE t SET a = $1 WHERE b = $2 AND c IS NOT NULL`},
		{"mysql", &MySQLStorage{driver: &MySQLDriver{}}, q},
	} {
		if got := Rebind(tc.s, q); got != tc.want {
			t.Errorf("%s: Rebind = %q; want %q", tc.name, got, tc.want)
		}
	}
}
