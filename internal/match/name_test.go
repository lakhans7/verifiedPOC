package match

import "testing"

func TestNormalize(t *testing.T) {
	if got := Normalize("M/s. Nimbus Retail Pvt. Ltd."); got != "NIMBUS RETAIL PRIVATE LIMITED" {
		t.Errorf("got %q", got)
	}
}

func TestScore(t *testing.T) {
	const auto, floor = 0.88, 0.65
	cases := []struct {
		a, b string
		want string // pass | warn | fail
	}{
		{"Rajesh Kumar Sharma", "RAJESH KUMAR SHARMA", "pass"},
		{"Nimbus Retail Pvt. Ltd.", "NIMBUS RETAIL PRIVATE LIMITED", "pass"},
		{"M/S SHARMA ELECTRONICS", "Sharma Electronics", "pass"},
		{"R K Sharma", "Rajesh Kumar Sharma", "pass"},          // initials
		{"Sharma Rajesh Kumar", "Rajesh Kumar Sharma", "pass"}, // reordered
		{"Rajesh Sharma", "Rajesh Kumar Sharma", "pass"},       // missing middle name
		{"Shri Rajesh Kumar Sharma", "RAJESH KUMAR SHARMA", "pass"},
		{"Rajesh Kumar Sharma", "RAJESH KUMAR SHARMAA", "pass"}, // OCR/typo
		{"Kumar", "Rajesh Kumar", "warn"},                       // too little overlap to auto-pass
		{"Anil Rao", "Sunil Reddy", "fail"},
		{"Gupta Traders", "Nimbus Retail Private Limited", "fail"},
	}
	for _, c := range cases {
		s := Score(c.a, c.b)
		got := "fail"
		switch {
		case s >= auto:
			got = "pass"
		case s >= floor:
			got = "warn"
		}
		if got != c.want {
			t.Errorf("Score(%q, %q) = %.3f (%s), want %s", c.a, c.b, s, got, c.want)
		}
	}
}
