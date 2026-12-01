// Package provider defines the registry-lookup interface. A real
// implementation wraps a KYC aggregator (Signzy, IDfy, Perfios/Karza,
// Surepass, Cashfree, Digio…) or direct sources (Protean PAN API, a GSP for
// GSTN, DigiLocker for Aadhaar). The verification engine only sees this
// interface, so swapping vendors is a one-file change.
package provider

import (
	"context"
	"errors"
)

// ErrNotFound means the registry definitively has no such record. This is a
// verification failure, not an outage, and is never retried.
var ErrNotFound = errors.New("record not found in registry")

// ErrRejected means the provider refused the request (bad input, auth or
// config problem). Retrying will not help, so it is not retried.
var ErrRejected = errors.New("request rejected by provider")

type PANRecord struct {
	PAN           string `json:"pan"`
	Name          string `json:"name"`
	Status        string `json:"status"`   // VALID | INVALID | DEACTIVATED
	Category      string `json:"category"` // Individual | Company | Firm ...
	AadhaarLinked bool   `json:"aadhaar_linked"`
}

type GSTRecord struct {
	GSTIN        string `json:"gstin"`
	LegalName    string `json:"legal_name"`
	TradeName    string `json:"trade_name"`
	Status       string `json:"status"`       // Active | Cancelled | Suspended | Inactive
	Constitution string `json:"constitution"` // Proprietorship | Partnership | LLP | Private Limited Company | Public Limited Company
	StateCode    string `json:"state_code"`
	Address      string `json:"address"`
	RegisteredOn string `json:"registered_on"`
}

type UdyamRecord struct {
	Number         string `json:"number"`
	EnterpriseName string `json:"enterprise_name"`
	Type           string `json:"type"` // Micro | Small | Medium
	Status         string `json:"status"`
	State          string `json:"state"`
	MajorActivity  string `json:"major_activity"`
}

type IECRecord struct {
	IEC      string `json:"iec"`
	FirmName string `json:"firm_name"`
	PAN      string `json:"pan"`
	Status   string `json:"status"` // Active | Cancelled | Suspended
}

// AadhaarRecord comes from DigiLocker / OKYC. Only the last 4 digits of the
// Aadhaar number are ever present.
type AadhaarRecord struct {
	RefID  string `json:"ref_id"`
	Name   string `json:"name"`
	DOB    string `json:"dob"`
	Gender string `json:"gender"`
	State  string `json:"state"`
	Last4  string `json:"last4"`
}

// OCRResult is what a document-extraction API read off an uploaded file.
type OCRResult struct {
	DocType    string            `json:"doc_type"`
	IDNumber   string            `json:"id_number"`
	Name       string            `json:"name"`
	Confidence float64           `json:"confidence,omitempty"`
	Fields     map[string]string `json:"fields,omitempty"`
}

// DigiLockerSession is returned when starting the Aadhaar consent flow. The
// seller is redirected to URL; after they consent, Ref is passed as the
// application's aadhaar_ref.
type DigiLockerSession struct {
	Ref string `json:"ref"`
	URL string `json:"url"`
}

type Provider interface {
	PAN(ctx context.Context, pan string) (*PANRecord, error)
	GST(ctx context.Context, gstin string) (*GSTRecord, error)
	Udyam(ctx context.Context, number string) (*UdyamRecord, error)
	IEC(ctx context.Context, iec string) (*IECRecord, error)
	Aadhaar(ctx context.Context, ref string) (*AadhaarRecord, error)

	// OCR extracts the identifier and name from an uploaded document.
	OCR(ctx context.Context, docType, contentType string, data []byte) (*OCRResult, error)
	// StartDigiLocker begins the Aadhaar consent flow.
	StartDigiLocker(ctx context.Context, redirectURL string) (*DigiLockerSession, error)
}
