package provider

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	mrand "math/rand/v2"
	"regexp"
	"strings"
	"time"

	"verifiedpoc/internal/validate"
)

// ErrUnavailable simulates a registry outage / timeout.
var ErrUnavailable = errors.New("upstream registry unavailable")

// Mock is an in-memory provider seeded with sample sellers that exercise each
// decision path. Any Aadhaar ref "DL-REF-TIMEOUT" simulates an outage.
type Mock struct {
	Latency time.Duration // max random latency per call; 0 in tests

	pan     map[string]PANRecord
	gst     map[string]GSTRecord
	udyam   map[string]UdyamRecord
	iec     map[string]IECRecord
	aadhaar map[string]AadhaarRecord
}

// GSTIN builds a checksum-valid GSTIN for a state code and PAN (entity no. 1).
func GSTIN(state, pan string) string {
	base := state + pan + "1Z"
	c, _ := validate.GSTINChecksum(base)
	return base + string(c)
}

func NewMock(latency time.Duration) *Mock {
	m := &Mock{
		Latency: latency,
		pan:     map[string]PANRecord{},
		gst:     map[string]GSTRecord{},
		udyam:   map[string]UdyamRecord{},
		iec:     map[string]IECRecord{},
		aadhaar: map[string]AadhaarRecord{},
	}

	// 1. Clean proprietorship — should auto-approve.
	m.addPAN("ABCPS1234K", "RAJESH KUMAR SHARMA", "Individual", true)
	m.addGST(GSTIN("29", "ABCPS1234K"), "RAJESH KUMAR SHARMA", "SHARMA ELECTRONICS", "Active", "Proprietorship", "29")
	m.udyam["UDYAM-KA-03-0012345"] = UdyamRecord{"UDYAM-KA-03-0012345", "SHARMA ELECTRONICS", "Micro", "Active", "KARNATAKA", "Trading"}
	m.iec["ABCPS1234K"] = IECRecord{"ABCPS1234K", "M/S SHARMA ELECTRONICS", "ABCPS1234K", "Active"}
	m.aadhaar["DL-REF-1001"] = AadhaarRecord{"DL-REF-1001", "Rajesh Kumar Sharma", "1988-04-12", "M", "Karnataka", "4821"}

	// 2. Private limited company, name written differently — should auto-approve.
	m.addPAN("AAKCN5678M", "NIMBUS RETAIL PRIVATE LIMITED", "Company", false)
	m.addGST(GSTIN("27", "AAKCN5678M"), "NIMBUS RETAIL PRIVATE LIMITED", "NIMBUS RETAIL", "Active", "Private Limited Company", "27")
	m.addPAN("BQWPM4321L", "PRIYA MEHTA", "Individual", true)
	m.aadhaar["DL-REF-2001"] = AadhaarRecord{"DL-REF-2001", "Priya Mehta", "1991-09-30", "F", "Maharashtra", "7310"}

	// 3. GST cancelled — should auto-reject.
	m.addPAN("CDEPG2468H", "SURESH GUPTA", "Individual", true)
	m.addGST(GSTIN("07", "CDEPG2468H"), "SURESH GUPTA", "GUPTA TRADERS", "Cancelled", "Proprietorship", "07")
	m.aadhaar["DL-REF-3001"] = AadhaarRecord{"DL-REF-3001", "Suresh Gupta", "1979-01-05", "M", "Delhi", "1180"}

	// 4. Aadhaar name doesn't match PAN — should go to manual review.
	m.addPAN("FGHPR1357Q", "ANIL RAO", "Individual", true)
	m.addGST(GSTIN("36", "FGHPR1357Q"), "ANIL RAO", "RAO FASHIONS", "Active", "Proprietorship", "36")
	m.aadhaar["DL-REF-4001"] = AadhaarRecord{"DL-REF-4001", "Sunil Reddy", "1985-07-21", "M", "Telangana", "5502"}

	return m
}

func (m *Mock) addPAN(pan, name, cat string, linked bool) {
	m.pan[pan] = PANRecord{pan, name, "VALID", cat, linked}
}

func (m *Mock) addGST(gstin, legal, trade, status, constitution, state string) {
	m.gst[gstin] = GSTRecord{gstin, legal, trade, status, constitution, state, "Sample address", "2021-06-01"}
}

func (m *Mock) wait(ctx context.Context) error {
	if m.Latency <= 0 {
		return ctx.Err()
	}
	select {
	case <-time.After(time.Duration(mrand.Int64N(int64(m.Latency)))):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func lookup[T any](ctx context.Context, m *Mock, table map[string]T, key string) (*T, error) {
	if err := m.wait(ctx); err != nil {
		return nil, err
	}
	r, ok := table[key]
	if !ok {
		return nil, ErrNotFound
	}
	return &r, nil
}

func (m *Mock) PAN(ctx context.Context, pan string) (*PANRecord, error) {
	return lookup(ctx, m, m.pan, pan)
}
func (m *Mock) GST(ctx context.Context, gstin string) (*GSTRecord, error) {
	return lookup(ctx, m, m.gst, gstin)
}
func (m *Mock) Udyam(ctx context.Context, n string) (*UdyamRecord, error) {
	return lookup(ctx, m, m.udyam, n)
}
func (m *Mock) IEC(ctx context.Context, iec string) (*IECRecord, error) {
	return lookup(ctx, m, m.iec, iec)
}
func (m *Mock) Aadhaar(ctx context.Context, ref string) (*AadhaarRecord, error) {
	if ref == "DL-REF-TIMEOUT" {
		return nil, ErrUnavailable
	}
	return lookup(ctx, m, m.aadhaar, ref)
}

var (
	mockIDPatterns = map[string]*regexp.Regexp{
		"pan_business":      regexp.MustCompile(`\b[A-Z]{5}[0-9]{4}[A-Z]\b`),
		"pan_personal":      regexp.MustCompile(`\b[A-Z]{5}[0-9]{4}[A-Z]\b`),
		"gst_certificate":   regexp.MustCompile(`\b[0-9]{2}[A-Z]{5}[0-9]{4}[A-Z][1-9A-Z]Z[0-9A-Z]\b`),
		"udyam_certificate": regexp.MustCompile(`UDYAM-[A-Z]{2}-[0-9]{2}-[0-9]{7}`),
		"iec_certificate":   regexp.MustCompile(`\b(?:[A-Z]{5}[0-9]{4}[A-Z]|[0-9]{10})\b`),
	}
	mockNameRe = regexp.MustCompile(`(?i)(?:legal name|name)\s*[:\-]\s*([A-Za-z .&/]+)`)
)

// OCR in the mock reads text straight out of the file bytes (e.g. an
// uncompressed PDF text stream) instead of doing real image OCR.
func (m *Mock) OCR(ctx context.Context, docType, _ string, data []byte) (*OCRResult, error) {
	if err := m.wait(ctx); err != nil {
		return nil, err
	}
	re, ok := mockIDPatterns[docType]
	if !ok {
		return nil, errors.New("unsupported document type")
	}
	text := string(data)
	res := &OCRResult{DocType: docType, Confidence: 0.95}
	res.IDNumber = re.FindString(strings.ToUpper(text))
	if mm := mockNameRe.FindStringSubmatch(text); mm != nil {
		res.Name = strings.TrimSpace(mm[1])
	}
	if res.IDNumber == "" {
		res.Confidence = 0
	}
	return res, nil
}

func (m *Mock) StartDigiLocker(ctx context.Context, redirectURL string) (*DigiLockerSession, error) {
	if err := m.wait(ctx); err != nil {
		return nil, err
	}
	b := make([]byte, 6)
	rand.Read(b)
	ref := "DL-MOCK-" + strings.ToUpper(hex.EncodeToString(b))
	return &DigiLockerSession{Ref: ref, URL: "https://digilocker.mock.invalid/authorize?ref=" + ref + "&redirect=" + redirectURL}, nil
}
