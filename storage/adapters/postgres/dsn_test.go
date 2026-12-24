package postgres

import "testing"

// The password in these DSNs is "hun" and "ter2" with a special character
// between them.
func TestWellFormed(t *testing.T) {
	cases := map[string]bool{
		"postgres://app:hunter2@db/app":                                       true,
		"postgresql://app:hunter2@db.example.com:5432/app?sslmode=disable":    true,
		"postgres://app:hun%2Fter2%40@db:5432/app":                            true,
		"postgres://app:hun:t$e!r2@db/app":                                    true,
		"postgres://app@db":                                                   true,
		"postgres:///app?host=/var/run/postgresql&user=app&password=hunter2":  true,
		"postgres://app:hunter2@%2Fvar%2Frun%2Fpostgresql/app":                true,
		"postgres://app:hunter2@db-1:5432,db_2:5433/app":                      true,
		"postgres://app:hunter2@[::1]:5432/app":                               true,
		"postgres://app:hunter2@[fe80::1%25br-lan]/app":                       true,
		"postgres://app:hunter2@db/app?options=-c%20search_path%3Dauth&a.b=1": true,

		"postgres://app:hun/ter2@db/app":                 false,
		"postgres://app:hun?ter2@db/app":                 false,
		"postgres://app:hun#ter2@db/app":                 false,
		"postgres://app:hun%zter2@db/app":                false,
		"postgres://app:hun@ter2@db/app":                 false,
		"postgres://app:hun@ter2/@db/app":                false,
		"postgres://app:hun@ter2?a=b@db/app":             false,
		"postgres://app:hun ter2@db/app":                 false,
		"postgres://app:hun[ter2@db/app":                 false,
		`postgres://app:hun"ter2@db/app`:                 false,
		`postgres://app:hun\ter2@db/app`:                 false,
		"postgres://app:hunter2/app":                     false,
		"postgres://app:hunter2":                         false,
		"postgres://app:@hun(ter2/app":                   false,
		"postgres://app:hunter2db:5432/app":              false,
		"postgres://app:hunter2@db:port/app":             false,
		"postgres://app:hunter2@db:65536/app":            false,
		"postgres://app:hunter2@db/app/more":             false,
		"postgres://app:12/hunter2":                      true, // port 12, database hunter2
		"postgres://app:12/ter2@db":                      false,
		"postgres://db/app?user=app&password=hun&ter2":   false,
		"postgres://db/app?user=app&password=hun&t[r2=x": false,
		"postgres://db/app?user=app&password=hun=ter2":   false,
		"postgres://db/app?user=app&password=hun@ter2":   false,
		"postgres://db/app?user=app&password=hun%zter2":  false,
		"postgres://db/app?user=app&password=hun#ter2":   false,

		"host=db user=app password=hunter2 dbname=app":                    true,
		"host = db  user\t=\napp password= hunter2 ":                      true,
		"host=/var/run/postgresql user=app password=hun@/?#%=ter2":        true,
		`host=db password='hun ter2' user=app`:                            true,
		`host=db password='hun\'t\\er2' user=app`:                         true,
		`host=db password=hun\ ter2 user=app`:                             true,
		`host=db user=app password=''`:                                    true,
		"host=db user=app password=":                                      true,
		" host=db user=app":                                               true,
		"host=db application_name='my app' search_path=auth TimeZone=UTC": true,

		"host=db password=hun ter2 user=app":        false,
		"host=db user=app password=hun ter2":        false,
		"host=db user=app password=hun\u00a0ter2":   false,
		"host=db password=hun t[r2=x user=app":      false,
		"host=db password='hun'ter2' user=app":      false,
		"host=db user=app password='hun'ter2'":      false,
		"host=db user=app password='hunter2":        false,
		`host=db user=app password='hunter2\'`:      false,
		`host=db user=app password=hunter2\`:        false,
		"app:hunter2@db/app":                        false,
		"postgre://app:hunter2@db/app":              false,
		"postgre://app:hunter2@db/app?sslmode=none": false,
		" postgres://app:hunter2@db/app":            false,
	}
	for dsn, want := range cases {
		if got := wellFormed(dsn); got != want {
			t.Errorf("wellFormed(%q) = %v, want %v", dsn, got, want)
		}
	}
}
