// Package model holds the domain types shared across the service.
package model

import (
	"fmt"
	"time"
)

type EntityType string

const (
	Proprietorship EntityType = "proprietorship"
	Partnership    EntityType = "partnership"
	LLP            EntityType = "llp"
	Company        EntityType = "company" // private / public limited
)

func (e EntityType) Valid() bool {
	switch e {
	case Proprietorship, Partnership, LLP, Company:
		return true
	}
	return false
}

// SellerInput is what the seller submits during registration.
//
// For a proprietorship, PersonalPAN == BusinessPAN. For other entities,
// PersonalPAN / AadhaarRef belong to the authorised signatory (director/partner).
type SellerInput struct {
	EntityType    EntityType `json:"entity_type"`
	BusinessName  string     `json:"business_name"`
	ApplicantName string     `json:"applicant_name"`
	StateCode     string     `json:"state_code,omitempty"` // 2-digit GST state code the seller declared, e.g. "29"

	BusinessPAN string `json:"business_pan"`
	PersonalPAN string `json:"personal_pan"`
	GSTIN       string `json:"gstin"`
	Udyam       string `json:"udyam,omitempty"`
	IEC         string `json:"iec,omitempty"`

	// AadhaarRef is a DigiLocker / OKYC consent reference returned after the
	// seller authenticates. The raw 12-digit Aadhaar number must never be sent
	// to or stored by this service.
	AadhaarRef string `json:"aadhaar_ref"`

	ConsentGiven bool      `json:"consent_given"`
	ConsentAt    time.Time `json:"consent_at"`
	ConsentIP    string    `json:"consent_ip,omitempty"`
}

type AppStatus string

const (
	StatusDraft        AppStatus = "draft" // created, waiting for documents; not yet queued
	StatusPending      AppStatus = "pending"
	StatusProcessing   AppStatus = "processing"
	StatusApproved     AppStatus = "approved"
	StatusRejected     AppStatus = "rejected"
	StatusManualReview AppStatus = "manual_review"
)

type CheckStatus string

const (
	CheckPass    CheckStatus = "pass"
	CheckWarn    CheckStatus = "warn"
	CheckFail    CheckStatus = "fail"
	CheckError   CheckStatus = "error" // source unavailable — never auto-reject on this
	CheckSkipped CheckStatus = "skipped"
)

// Severity decides what a failing check does to the outcome.
type Severity string

const (
	Hard Severity = "hard" // fail => auto-reject
	Soft Severity = "soft" // fail/warn => manual review
)

type Check struct {
	ID       string      `json:"id"`
	Status   CheckStatus `json:"status"`
	Severity Severity    `json:"severity"`
	Message  string      `json:"message"`
	Score    *float64    `json:"score,omitempty"`
}

type Decision string

const (
	DecisionApprove Decision = "approve"
	DecisionReject  Decision = "reject"
	DecisionManual  Decision = "manual_review"
)

type Result struct {
	Decision    Decision       `json:"decision"`
	Reasons     []string       `json:"reasons"`
	Checks      []Check        `json:"checks"`
	Evidence    map[string]any `json:"evidence,omitempty"` // raw registry responses, for audit
	CompletedAt time.Time      `json:"completed_at"`
}

type Review struct {
	Reviewer  string    `json:"reviewer"`
	Decision  Decision  `json:"decision"`
	Note      string    `json:"note"`
	DecidedAt time.Time `json:"decided_at"`
}

type Event struct {
	At      time.Time `json:"at"`
	Type    string    `json:"type"`
	Message string    `json:"message"`
}

func (s AppStatus) Final() bool { return s == StatusApproved || s == StatusRejected }

type Application struct {
	ID            string      `json:"id"`
	Status        AppStatus   `json:"status"`
	Input         SellerInput `json:"input"`
	Result        *Result     `json:"result,omitempty"`
	Review        *Review     `json:"review,omitempty"`
	Events        []Event     `json:"events"`
	SourceRetries int         `json:"source_retries"` // automatic re-runs after registry outages
	CreatedAt     time.Time   `json:"created_at"`
	UpdatedAt     time.Time   `json:"updated_at"`
	DecidedAt     *time.Time  `json:"decided_at,omitempty"`
	PurgedAt      *time.Time  `json:"purged_at,omitempty"`
}

// AddEvent appends an audit event and bumps UpdatedAt.
func (a *Application) AddEvent(typ, format string, args ...any) {
	now := time.Now().UTC()
	a.UpdatedAt = now
	a.Events = append(a.Events, Event{At: now, Type: typ, Message: fmt.Sprintf(format, args...)})
}

// DocType is an uploaded business/personal document. Aadhaar images are
// deliberately not accepted — Aadhaar comes only via DigiLocker/OKYC.
type DocType string

const (
	DocPANBusiness DocType = "pan_business"
	DocPANPersonal DocType = "pan_personal"
	DocGST         DocType = "gst_certificate"
	DocUdyam       DocType = "udyam_certificate"
	DocIEC         DocType = "iec_certificate"
)

func (d DocType) Valid() bool {
	switch d {
	case DocPANBusiness, DocPANPersonal, DocGST, DocUdyam, DocIEC:
		return true
	}
	return false
}

type Document struct {
	ID            string    `json:"id"`
	ApplicationID string    `json:"application_id"`
	Type          DocType   `json:"type"`
	Filename      string    `json:"filename"`
	ContentType   string    `json:"content_type"`
	Size          int64     `json:"size"`
	SHA256        string    `json:"sha256"`
	BlobKey       string    `json:"-"`
	CreatedAt     time.Time `json:"created_at"`
}
