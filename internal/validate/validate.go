// Package validate does offline format checks on Indian KYC/KYB identifiers.
// These are free and instant, so they run before any paid registry lookup.
package validate

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var (
	panRe    = regexp.MustCompile(`^[A-Z]{5}[0-9]{4}[A-Z]$`)
	gstinRe  = regexp.MustCompile(`^[0-9]{2}[A-Z]{5}[0-9]{4}[A-Z][1-9A-Z][A-Z0-9][0-9A-Z]$`)
	udyamRe  = regexp.MustCompile(`^UDYAM-[A-Z]{2}-[0-9]{2}-[0-9]{7}$`)
	iecRe    = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	digitsRe = regexp.MustCompile(`^[0-9]{12}$`)
)

// PANHolderTypes maps the 4th character of a PAN to the holder category.
var PANHolderTypes = map[byte]string{
	'P': "Individual",
	'C': "Company",
	'H': "HUF",
	'F': "Firm / LLP",
	'A': "Association of Persons",
	'T': "Trust",
	'B': "Body of Individuals",
	'L': "Local Authority",
	'J': "Artificial Juridical Person",
	'G': "Government",
}

// GSTStates maps GST state codes to names.
var GSTStates = map[string]string{
	"01": "Jammu & Kashmir", "02": "Himachal Pradesh", "03": "Punjab", "04": "Chandigarh",
	"05": "Uttarakhand", "06": "Haryana", "07": "Delhi", "08": "Rajasthan", "09": "Uttar Pradesh",
	"10": "Bihar", "11": "Sikkim", "12": "Arunachal Pradesh", "13": "Nagaland", "14": "Manipur",
	"15": "Mizoram", "16": "Tripura", "17": "Meghalaya", "18": "Assam", "19": "West Bengal",
	"20": "Jharkhand", "21": "Odisha", "22": "Chhattisgarh", "23": "Madhya Pradesh", "24": "Gujarat",
	"25": "Daman & Diu", "26": "Dadra & Nagar Haveli and Daman & Diu", "27": "Maharashtra",
	"28": "Andhra Pradesh (old)", "29": "Karnataka", "30": "Goa", "31": "Lakshadweep", "32": "Kerala",
	"33": "Tamil Nadu", "34": "Puducherry", "35": "Andaman & Nicobar", "36": "Telangana",
	"37": "Andhra Pradesh", "38": "Ladakh", "97": "Other Territory",
}

// Clean upper-cases and strips whitespace/hyphens-free noise from an identifier.
func Clean(s string) string {
	return strings.ToUpper(strings.Join(strings.Fields(s), ""))
}

func PAN(pan string) error {
	if !panRe.MatchString(pan) {
		return errors.New("PAN must look like AAAAA9999A")
	}
	if _, ok := PANHolderTypes[pan[3]]; !ok {
		return fmt.Errorf("PAN 4th character %q is not a valid holder type", pan[3])
	}
	return nil
}

const gstAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"

// GSTINChecksum computes the 15th (check) character for the first 14 chars.
func GSTINChecksum(first14 string) (byte, error) {
	if len(first14) != 14 {
		return 0, errors.New("need exactly 14 characters")
	}
	sum := 0
	for i := 0; i < 14; i++ {
		v := strings.IndexByte(gstAlphabet, first14[i])
		if v < 0 {
			return 0, fmt.Errorf("invalid character %q", first14[i])
		}
		factor := 1
		if i%2 == 1 {
			factor = 2
		}
		p := v * factor
		sum += p/36 + p%36
	}
	return gstAlphabet[(36-sum%36)%36], nil
}

func GSTIN(g string) error {
	if len(g) != 15 || !gstinRe.MatchString(g) {
		return errors.New("GSTIN must be 15 chars: 2-digit state + PAN + entity no. + Z + checksum")
	}
	if _, ok := GSTStates[g[:2]]; !ok {
		return fmt.Errorf("unknown GST state code %q", g[:2])
	}
	if err := PAN(g[2:12]); err != nil {
		return fmt.Errorf("embedded PAN invalid: %w", err)
	}
	want, err := GSTINChecksum(g[:14])
	if err != nil {
		return err
	}
	if g[14] != want {
		return errors.New("GSTIN checksum digit does not match (likely a typo)")
	}
	return nil
}

// PANFromGSTIN returns the PAN embedded in characters 3–12 of a GSTIN.
func PANFromGSTIN(g string) string {
	if len(g) < 12 {
		return ""
	}
	return g[2:12]
}

func Udyam(u string) error {
	if !udyamRe.MatchString(u) {
		return errors.New("Udyam number must look like UDYAM-XX-00-0000000")
	}
	return nil
}

func IEC(i string) error {
	if !iecRe.MatchString(i) {
		return errors.New("IEC must be 10 alphanumeric characters")
	}
	return nil
}

// LooksLikeAadhaar reports whether s is a raw 12-digit Aadhaar number, which
// callers must not send. Used to reject requests that leak it.
func LooksLikeAadhaar(s string) bool {
	s = strings.NewReplacer(" ", "", "-", "").Replace(s)
	return digitsRe.MatchString(s) && s[0] >= '2'
}
