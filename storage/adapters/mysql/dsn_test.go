package mysql

import "testing"

// The password in these DSNs is "hun" and "ter2" with a special character
// between them.
func TestWellFormed(t *testing.T) {
	cases := map[string]bool{
		"app:hunter2@tcp(db:3306)/app":                       true,
		"app:hunter2@tcp(db:3306)/app?tls=true&parseTime=1":  true,
		"app:hunter2@tcp([fe80::1%25eth0]:3306)/app":         true,
		"app:hunter2@unix(/run/mysqld/mysqld.sock)/app":      true,
		"app:hunter2@cloud-sql+x_1.2(project:region:db)/app": true,
		"app:hunter2@tcp/app":                                true,
		"app:hunter2@unix/app":                               true,
		"app:hunter2@/app":                                   true,
		"/app":                                               true,
		"/":                                                  true,
		"app:hun@/:( )?#%'ter2@tcp(db:3306)/app":             true,

		"app:hunter2/app":                   false,
		"app:hunter2":                       false,
		"app:hunter2@tcp(db:3306)":          false,
		"app:hun/ter2@tcp(db:3306)":         false,
		"app:hun@ter2/@tcp(db:3306)":        false,
		"app:hunter2tcp(db:3306)/app":       false,
		"app:hunter2(db:3306)/app":          false,
		"app:hun@ter2/app":                  false,
		"app:hunter2@tcp(db:3306/app":       false,
		"app:hunter2@tcp(db:3306)x/app":     false,
		"app:hunter2@db:3306/app":           false,
		"mysql://app:hunter2@db:3306/app":   false,
		"app:hunter2@tcp(db:3306)/app?a=b@": false,
	}
	for dsn, want := range cases {
		if got := wellFormed(dsn); got != want {
			t.Errorf("wellFormed(%q) = %v, want %v", dsn, got, want)
		}
	}
}
