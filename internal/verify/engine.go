// Package verify runs the full verification pipeline for one seller:
// consent → offline format checks → structural cross-checks → registry
// lookups (concurrent, with retry) → record checks → decision.
package verify

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"verifiedpoc/internal/match"
	"verifiedpoc/internal/model"
	"verifiedpoc/internal/provider"
	"verifiedpoc/internal/validate"
)

type Config struct {
	NameAutoApprove  float64       // score >= this passes
	NameManualFloor  float64       // score >= this warns, below fails (both => manual review)
	LookupTimeout    time.Duration // per registry call
	Retries          int           // attempts per call on transient errors
	RetryBackoff     time.Duration // base backoff, doubled each attempt
	RequiredDocs     []model.DocType
	OCRMinConfidence float64 // below this an OCR read is treated as unreadable
}

// Document is an uploaded file to OCR and cross-check against the typed data.
type Document struct {
	ID          string
	Type        model.DocType
	ContentType string
	Data        []byte
	// DuplicateOf lists other applications where the identical file (same
	// SHA-256) was uploaded — a strong document-reuse signal.
	DuplicateOf []string
}

// Extra is context beyond the seller's own input, supplied by the caller.
type Extra struct {
	Documents []Document
	// SameGSTIN lists other live (non-rejected) applications with this GSTIN.
	SameGSTIN []string
}

func DefaultConfig() Config {
	return Config{
		NameAutoApprove:  0.88,
		NameManualFloor:  0.65,
		LookupTimeout:    10 * time.Second,
		Retries:          3,
		RetryBackoff:     500 * time.Millisecond,
		OCRMinConfidence: 0.5,
	}
}

type Engine struct {
	p   provider.Provider
	cfg Config
}

func New(p provider.Provider, cfg Config) *Engine { return &Engine{p: p, cfg: cfg} }

type run struct {
	cfg      Config
	checks   []model.Check
	evidence map[string]any
}

func (r *run) add(id string, st model.CheckStatus, sev model.Severity, format string, a ...any) {
	r.checks = append(r.checks, model.Check{ID: id, Status: st, Severity: sev, Message: fmt.Sprintf(format, a...)})
}

func (r *run) failed() bool {
	for _, c := range r.checks {
		if c.Status == model.CheckFail && c.Severity == model.Hard {
			return true
		}
	}
	return false
}

// name compares two names and records a soft check with the score.
func (r *run) name(id, labelA, a, labelB, b string) {
	s := match.Score(a, b)
	st := model.CheckPass
	switch {
	case s < r.cfg.NameManualFloor:
		st = model.CheckFail
	case s < r.cfg.NameAutoApprove:
		st = model.CheckWarn
	}
	score := float64(int(s*1000)) / 1000
	r.checks = append(r.checks, model.Check{
		ID: id, Status: st, Severity: model.Soft, Score: &score,
		Message: fmt.Sprintf("%s %q vs %s %q", labelA, a, labelB, b),
	})
}

func (e *Engine) Verify(ctx context.Context, in model.SellerInput, extra Extra) *model.Result {
	r := &run{cfg: e.cfg, evidence: map[string]any{}}

	// 1. Consent (DPDP Act) — nothing is looked up without it.
	if !in.ConsentGiven {
		r.add("consent", model.CheckFail, model.Hard, "seller consent for verification not recorded")
		return finish(r)
	}
	r.add("consent", model.CheckPass, model.Hard, "consent recorded at %s", in.ConsentAt.Format(time.RFC3339))

	// 2. Offline format checks. Stop before paying for lookups if any fail.
	e.formatChecks(r, in)
	if r.failed() {
		return finish(r)
	}

	// 3. Structural cross-checks — free and very strong.
	e.structuralChecks(r, in)
	if r.failed() {
		return finish(r)
	}

	if len(extra.SameGSTIN) > 0 {
		r.add("cross.duplicate_gstin", model.CheckFail, model.Soft, "GSTIN already used by application(s) %s", strings.Join(extra.SameGSTIN, ", "))
	}

	// 4. Registry lookups and document OCR, concurrently.
	l := e.lookup(ctx, in, extra.Documents)

	// 5. Checks against registry records and documents.
	e.recordChecks(r, in, l)
	e.documentChecks(r, in, l, extra.Documents)
	return finish(r)
}

func (e *Engine) formatChecks(r *run, in model.SellerInput) {
	type f struct {
		id, val  string
		required bool
		fn       func(string) error
	}
	for _, c := range []f{
		{"format.business_pan", in.BusinessPAN, true, validate.PAN},
		{"format.personal_pan", in.PersonalPAN, true, validate.PAN},
		{"format.gstin", in.GSTIN, true, validate.GSTIN},
		{"format.udyam", in.Udyam, false, validate.Udyam},
		{"format.iec", in.IEC, false, validate.IEC},
	} {
		switch {
		case c.val == "" && c.required:
			r.add(c.id, model.CheckFail, model.Hard, "missing")
		case c.val == "":
			r.add(c.id, model.CheckSkipped, model.Soft, "not provided")
		default:
			if err := c.fn(c.val); err != nil {
				r.add(c.id, model.CheckFail, model.Hard, "%v", err)
			} else {
				r.add(c.id, model.CheckPass, model.Hard, "ok")
			}
		}
	}
	if in.AadhaarRef == "" {
		r.add("format.aadhaar_ref", model.CheckFail, model.Hard, "missing DigiLocker/OKYC reference")
	}
}

// expected PAN 4th char and GST constitution keyword for each entity type.
var entityPANType = map[model.EntityType]byte{
	model.Proprietorship: 'P', model.Partnership: 'F', model.LLP: 'F', model.Company: 'C',
}
var entityConstitution = map[model.EntityType]string{
	model.Proprietorship: "PROPRIETOR", model.Partnership: "PARTNERSHIP",
	model.LLP: "LIABILITY", model.Company: "COMPANY",
}

func (e *Engine) structuralChecks(r *run, in model.SellerInput) {
	if p := validate.PANFromGSTIN(in.GSTIN); p == in.BusinessPAN {
		r.add("cross.gstin_pan", model.CheckPass, model.Hard, "GSTIN embeds business PAN")
	} else {
		r.add("cross.gstin_pan", model.CheckFail, model.Hard, "GSTIN embeds PAN %s, but business PAN is %s", p, in.BusinessPAN)
	}

	if want := entityPANType[in.EntityType]; in.BusinessPAN[3] == want {
		r.add("cross.pan_entity_type", model.CheckPass, model.Soft, "PAN type matches %s", in.EntityType)
	} else {
		r.add("cross.pan_entity_type", model.CheckFail, model.Soft, "PAN holder type is %s, expected %s for %s",
			validate.PANHolderTypes[in.BusinessPAN[3]], validate.PANHolderTypes[want], in.EntityType)
	}

	if in.PersonalPAN[3] != 'P' {
		r.add("cross.personal_pan_individual", model.CheckFail, model.Hard, "personal PAN is not an individual PAN")
	}

	if in.EntityType == model.Proprietorship {
		if in.PersonalPAN == in.BusinessPAN {
			r.add("cross.proprietor_pan", model.CheckPass, model.Hard, "proprietor PAN equals business PAN")
		} else {
			r.add("cross.proprietor_pan", model.CheckFail, model.Hard, "for a proprietorship, personal PAN must equal business PAN")
		}
	}

	if in.StateCode != "" {
		if gs := in.GSTIN[:2]; gs == in.StateCode {
			r.add("cross.state", model.CheckPass, model.Soft, "GSTIN state %s matches declared state", validate.GSTStates[gs])
		} else {
			r.add("cross.state", model.CheckFail, model.Soft, "GSTIN is registered in %s, seller declared %s",
				validate.GSTStates[gs], validate.GSTStates[in.StateCode])
		}
	}
}

type lookups struct {
	bizPAN, personalPAN *provider.PANRecord
	gst                 *provider.GSTRecord
	udyam               *provider.UdyamRecord
	iec                 *provider.IECRecord
	aadhaar             *provider.AadhaarRecord

	bizPANErr, personalPANErr, gstErr, udyamErr, iecErr, aadhaarErr error

	ocr    []*provider.OCRResult // parallel to documents
	ocrErr []error
}

func (e *Engine) lookup(ctx context.Context, in model.SellerInput, docs []Document) *lookups {
	l := &lookups{ocr: make([]*provider.OCRResult, len(docs)), ocrErr: make([]error, len(docs))}
	var wg sync.WaitGroup
	for i, d := range docs {
		wg.Go(func() {
			l.ocr[i], l.ocrErr[i] = call(ctx, e.cfg, string(d.Type), func(ctx context.Context, t string) (*provider.OCRResult, error) {
				return e.p.OCR(ctx, t, d.ContentType, d.Data)
			})
		})
	}
	wg.Go(func() { l.bizPAN, l.bizPANErr = call(ctx, e.cfg, in.BusinessPAN, e.p.PAN) })
	if in.PersonalPAN != in.BusinessPAN {
		wg.Go(func() { l.personalPAN, l.personalPANErr = call(ctx, e.cfg, in.PersonalPAN, e.p.PAN) })
	}
	wg.Go(func() { l.gst, l.gstErr = call(ctx, e.cfg, in.GSTIN, e.p.GST) })
	wg.Go(func() { l.aadhaar, l.aadhaarErr = call(ctx, e.cfg, in.AadhaarRef, e.p.Aadhaar) })
	if in.Udyam != "" {
		wg.Go(func() { l.udyam, l.udyamErr = call(ctx, e.cfg, in.Udyam, e.p.Udyam) })
	}
	if in.IEC != "" {
		wg.Go(func() { l.iec, l.iecErr = call(ctx, e.cfg, in.IEC, e.p.IEC) })
	}
	wg.Wait()
	if in.PersonalPAN == in.BusinessPAN {
		l.personalPAN, l.personalPANErr = l.bizPAN, l.bizPANErr
	}
	return l
}

// call runs one registry lookup with a timeout and retries transient errors
// with exponential backoff. ErrNotFound is definitive and not retried.
func call[T any](ctx context.Context, cfg Config, key string, fn func(context.Context, string) (*T, error)) (*T, error) {
	var err error
	backoff := cfg.RetryBackoff
	for attempt := 0; attempt < max(1, cfg.Retries); attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(backoff):
				backoff *= 2
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		cctx, cancel := context.WithTimeout(ctx, cfg.LookupTimeout)
		var rec *T
		rec, err = fn(cctx, key)
		cancel()
		if err == nil || errors.Is(err, provider.ErrNotFound) || errors.Is(err, provider.ErrRejected) {
			return rec, err
		}
	}
	return nil, err
}

// lookupOutcome records not-found as a hard fail and outages as an error
// (manual review, never auto-reject). Returns true if the record is usable.
func lookupOutcome(r *run, id, doc string, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, provider.ErrNotFound):
		r.add(id, model.CheckFail, model.Hard, "%s not found in registry", doc)
	default:
		r.add(id, model.CheckError, model.Soft, "%s registry unavailable after retries: %v", doc, err)
	}
	return false
}

func active(status string) bool {
	s := strings.ToUpper(status)
	return s == "ACTIVE" || s == "VALID"
}

func (e *Engine) recordChecks(r *run, in model.SellerInput, l *lookups) {
	// Business PAN
	if lookupOutcome(r, "registry.business_pan", "business PAN", l.bizPANErr) {
		r.evidence["business_pan"] = l.bizPAN
		if active(l.bizPAN.Status) {
			r.add("registry.business_pan", model.CheckPass, model.Hard, "PAN is %s", l.bizPAN.Status)
		} else {
			r.add("registry.business_pan", model.CheckFail, model.Hard, "PAN status is %s", l.bizPAN.Status)
		}
	}

	// Personal PAN (only a separate check when it differs from business PAN)
	if in.PersonalPAN != in.BusinessPAN && lookupOutcome(r, "registry.personal_pan", "personal PAN", l.personalPANErr) {
		r.evidence["personal_pan"] = l.personalPAN
		if active(l.personalPAN.Status) {
			r.add("registry.personal_pan", model.CheckPass, model.Hard, "PAN is %s", l.personalPAN.Status)
		} else {
			r.add("registry.personal_pan", model.CheckFail, model.Hard, "PAN status is %s", l.personalPAN.Status)
		}
	}
	if l.personalPAN != nil {
		if l.personalPAN.AadhaarLinked {
			r.add("registry.pan_aadhaar_link", model.CheckPass, model.Soft, "individual PAN is linked to Aadhaar")
		} else {
			r.add("registry.pan_aadhaar_link", model.CheckFail, model.Soft, "individual PAN not linked to Aadhaar (may be inoperative)")
		}
	}

	// GST
	if lookupOutcome(r, "registry.gst", "GSTIN", l.gstErr) {
		r.evidence["gst"] = l.gst
		if active(l.gst.Status) {
			r.add("registry.gst", model.CheckPass, model.Hard, "GST registration is Active since %s", l.gst.RegisteredOn)
		} else {
			r.add("registry.gst", model.CheckFail, model.Hard, "GST registration is %s", l.gst.Status)
		}
		if strings.Contains(strings.ToUpper(l.gst.Constitution), entityConstitution[in.EntityType]) {
			r.add("registry.gst_constitution", model.CheckPass, model.Soft, "constitution %q matches %s", l.gst.Constitution, in.EntityType)
		} else {
			r.add("registry.gst_constitution", model.CheckFail, model.Soft, "GST constitution is %q, seller declared %s", l.gst.Constitution, in.EntityType)
		}
	}

	// Aadhaar (DigiLocker) — keep only masked data as evidence.
	if lookupOutcome(r, "registry.aadhaar", "Aadhaar (DigiLocker)", l.aadhaarErr) {
		r.evidence["aadhaar"] = map[string]string{"ref_id": l.aadhaar.RefID, "name": l.aadhaar.Name, "last4": "XXXX-XXXX-" + l.aadhaar.Last4}
		r.add("registry.aadhaar", model.CheckPass, model.Hard, "Aadhaar fetched via DigiLocker")
	}

	// Udyam
	if in.Udyam != "" && lookupOutcome(r, "registry.udyam", "Udyam", l.udyamErr) {
		r.evidence["udyam"] = l.udyam
		if active(l.udyam.Status) {
			r.add("registry.udyam", model.CheckPass, model.Hard, "Udyam %s enterprise, %s", l.udyam.Type, l.udyam.Status)
		} else {
			r.add("registry.udyam", model.CheckFail, model.Hard, "Udyam status is %s", l.udyam.Status)
		}
	}

	// IEC
	if in.IEC != "" && lookupOutcome(r, "registry.iec", "IEC", l.iecErr) {
		r.evidence["iec"] = l.iec
		if active(l.iec.Status) {
			r.add("registry.iec", model.CheckPass, model.Hard, "IEC is %s", l.iec.Status)
		} else {
			r.add("registry.iec", model.CheckFail, model.Hard, "IEC status is %s", l.iec.Status)
		}
		if l.iec.PAN == in.BusinessPAN {
			r.add("cross.iec_pan", model.CheckPass, model.Hard, "IEC is registered against business PAN")
		} else {
			r.add("cross.iec_pan", model.CheckFail, model.Hard, "IEC is registered against PAN %s, not %s", l.iec.PAN, in.BusinessPAN)
		}
	}

	// Name matching — only where both sides are available.
	if l.gst != nil && l.bizPAN != nil {
		r.name("name.gst_legal_vs_pan", "GST legal name", l.gst.LegalName, "PAN name", l.bizPAN.Name)
	}
	if l.gst != nil {
		r.name("name.declared_business", "declared business name", in.BusinessName, "GST name", bestOf(in.BusinessName, l.gst.TradeName, l.gst.LegalName))
	}
	if l.aadhaar != nil && l.personalPAN != nil {
		r.name("name.aadhaar_vs_pan", "Aadhaar name", l.aadhaar.Name, "PAN name", l.personalPAN.Name)
	}
	if l.aadhaar != nil && in.ApplicantName != "" {
		r.name("name.applicant_vs_aadhaar", "applicant name", in.ApplicantName, "Aadhaar name", l.aadhaar.Name)
	}
	if l.udyam != nil && l.gst != nil {
		r.name("name.udyam_vs_gst", "Udyam name", l.udyam.EnterpriseName, "GST name", bestOf(l.udyam.EnterpriseName, l.gst.TradeName, l.gst.LegalName))
	}
	if l.iec != nil && l.gst != nil {
		r.name("name.iec_vs_gst", "IEC firm name", l.iec.FirmName, "GST name", bestOf(l.iec.FirmName, l.gst.TradeName, l.gst.LegalName))
	}
}

func (e *Engine) documentChecks(r *run, in model.SellerInput, l *lookups, docs []Document) {
	have := map[model.DocType]bool{}
	for _, d := range docs {
		have[d.Type] = true
	}
	for _, t := range e.cfg.RequiredDocs {
		if t == model.DocUdyam && in.Udyam == "" || t == model.DocIEC && in.IEC == "" {
			continue // only required when the number was provided
		}
		if !have[t] {
			r.add("doc."+string(t)+".missing", model.CheckFail, model.Soft, "required document %s not uploaded", t)
		}
	}

	ocrEvidence := map[string]any{}
	for i, d := range docs {
		id := "doc." + string(d.Type)
		if len(d.DuplicateOf) > 0 {
			r.add(id+".duplicate", model.CheckFail, model.Soft, "identical file already uploaded for application(s) %s", strings.Join(d.DuplicateOf, ", "))
		}
		res, err := l.ocr[i], l.ocrErr[i]
		if err != nil {
			r.add(id+".ocr", model.CheckError, model.Soft, "OCR failed: %v", err)
			continue
		}
		ocrEvidence[d.ID] = res

		wantID, wantName := e.expected(d.Type, in, l, res.Name)
		if res.IDNumber == "" || (res.Confidence > 0 && res.Confidence < e.cfg.OCRMinConfidence) {
			r.add(id+".id", model.CheckWarn, model.Soft, "could not read the number on the document (confidence %.2f)", res.Confidence)
		} else if wantID != "" && res.IDNumber != wantID {
			// Soft, not hard: OCR can misread. A reviewer looks at the image.
			r.add(id+".id", model.CheckFail, model.Soft, "document shows %s but seller entered %s", res.IDNumber, wantID)
		} else {
			r.add(id+".id", model.CheckPass, model.Soft, "document number matches %s", wantID)
		}
		if res.Name != "" && wantName != "" {
			r.name(id+".name", "name on document", res.Name, "registry name", wantName)
		}
	}
	if len(ocrEvidence) > 0 {
		r.evidence["ocr"] = ocrEvidence
	}
}

// expected returns the typed identifier and the registry name a document of
// this type should show.
func (e *Engine) expected(t model.DocType, in model.SellerInput, l *lookups, ocrName string) (id, name string) {
	switch t {
	case model.DocPANBusiness:
		if l.bizPAN != nil {
			name = l.bizPAN.Name
		}
		return in.BusinessPAN, name
	case model.DocPANPersonal:
		if l.personalPAN != nil {
			name = l.personalPAN.Name
		}
		return in.PersonalPAN, name
	case model.DocGST:
		if l.gst != nil {
			name = bestOf(ocrName, l.gst.LegalName, l.gst.TradeName)
		}
		return in.GSTIN, name
	case model.DocUdyam:
		if l.udyam != nil {
			name = l.udyam.EnterpriseName
		}
		return in.Udyam, name
	case model.DocIEC:
		if l.iec != nil {
			name = l.iec.FirmName
		}
		return in.IEC, name
	}
	return "", ""
}

// bestOf returns whichever candidate matches target best (GST has both a
// legal and a trade name; documents may use either).
func bestOf(target string, candidates ...string) string {
	best, bestScore := "", -1.0
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if s := match.Score(target, c); s > bestScore {
			best, bestScore = c, s
		}
	}
	return best
}

func finish(r *run) *model.Result {
	res := &model.Result{Checks: r.checks, Evidence: r.evidence, CompletedAt: time.Now().UTC()}
	var hard, soft []string
	for _, c := range r.checks {
		switch {
		case c.Status == model.CheckFail && c.Severity == model.Hard:
			hard = append(hard, c.ID+": "+c.Message)
		case c.Status == model.CheckFail || c.Status == model.CheckWarn || c.Status == model.CheckError:
			soft = append(soft, c.ID+": "+c.Message)
		}
	}
	switch {
	case len(hard) > 0:
		res.Decision, res.Reasons = model.DecisionReject, hard
	case len(soft) > 0:
		res.Decision, res.Reasons = model.DecisionManual, soft
	default:
		res.Decision, res.Reasons = model.DecisionApprove, []string{"all checks passed"}
	}
	return res
}
