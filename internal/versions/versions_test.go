package versions

import "testing"

func TestIsUpgrade(t *testing.T) {
	cases := []struct {
		from, to, jump string
		want           bool
	}{
		{"6.3.1", "6.3.4", Patch, true},
		{"6.3.1", "6.4.0", Patch, false},
		{"6.3.1", "6.9.0", Minor, true},
		{"6.3.1", "7.0.0", Minor, false},
		{"6.3.1", "7.0.0", Major, true},
		{"6.3.1", "8.0.0", Major, false},
		{"1.30", "1.31", Minor, true},                       // EKS
		{"1.30.4-gke.100", "1.30.5-gke.7", Patch, true},     // GKE patch
		{"1.30.5-gke.1014001", "1.31.1-gke.1", Minor, true}, // GKE minor
		{"POSTGRES_15", "POSTGRES_16", Major, true},         // Cloud SQL
		{"POSTGRES_15", "POSTGRES_17", Major, false},
		{"POSTGRES_15", "MYSQL_8_0", Major, false},
		{"v1.29.0-eksbuild.1", "v1.29.0-eksbuild.2", Patch, true}, // EKS add-on build
		{"6.4.0", "6.4.0-rc.1", Major, false},
		{"6.4.0", "6.3.9", Major, false},
		{"6.4.0", "6.4.0", Major, false},
		{"latest", "6.4.0", Major, false},
	}
	for _, c := range cases {
		if got := IsUpgrade(c.from, c.to, c.jump); got != c.want {
			t.Errorf("IsUpgrade(%s, %s, %s) = %v", c.from, c.to, c.jump, got)
		}
	}
}
