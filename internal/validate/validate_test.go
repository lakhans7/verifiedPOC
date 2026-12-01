package validate

import "testing"

func TestPAN(t *testing.T) {
	for pan, ok := range map[string]bool{
		"ABCPS1234K": true, "AAKCN5678M": true,
		"ABCXS1234K": false, // X is not a holder type
		"ABCP1234K":  false, "abcps1234k": false, "1BCPS1234K": false,
	} {
		if got := PAN(pan) == nil; got != ok {
			t.Errorf("PAN(%q) valid=%v, want %v", pan, got, ok)
		}
	}
}

func TestGSTIN(t *testing.T) {
	for g, ok := range map[string]bool{
		"27AAPFU0939F1ZV": true, // public sample GSTIN
		"29ABCPS1234K1ZI": true,
		"29ABCPS1234K1ZJ": false, // bad checksum
		"99ABCPS1234K1ZI": false, // unknown state
		"29ABCPS1234K0ZI": false, // entity number cannot be 0
		"29ABCPS1234K1Z":  false,
	} {
		if got := GSTIN(g) == nil; got != ok {
			t.Errorf("GSTIN(%q) valid=%v, want %v (err=%v)", g, got, ok, GSTIN(g))
		}
	}
	if PANFromGSTIN("29ABCPS1234K1ZI") != "ABCPS1234K" {
		t.Error("PANFromGSTIN")
	}
}

func TestUdyamIEC(t *testing.T) {
	if Udyam("UDYAM-KA-03-0012345") != nil || Udyam("UDYAM-KA-3-0012345") == nil {
		t.Error("Udyam")
	}
	if IEC("ABCPS1234K") != nil || IEC("ABC") == nil {
		t.Error("IEC")
	}
}

func TestLooksLikeAadhaar(t *testing.T) {
	for s, want := range map[string]bool{
		"2345 6789 0123": true, "234567890123": true, "1234-5678-9012": false,
		"DL-REF-1001": false, "12345": false,
	} {
		if LooksLikeAadhaar(s) != want {
			t.Errorf("LooksLikeAadhaar(%q) != %v", s, want)
		}
	}
}
