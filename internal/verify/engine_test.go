package verify

import (
	"context"
	"testing"
	"time"

	"verifiedpoc/internal/model"
	"verifiedpoc/internal/provider"
)

func engine() *Engine {
	cfg := DefaultConfig()
	cfg.RetryBackoff = time.Millisecond
	return New(provider.NewMock(0), cfg)
}

func base() model.SellerInput {
	return model.SellerInput{
		EntityType: model.Proprietorship, BusinessName: "Sharma Electronics", ApplicantName: "Rajesh Kumar Sharma",
		StateCode: "29", BusinessPAN: "ABCPS1234K", PersonalPAN: "ABCPS1234K",
		GSTIN: "29ABCPS1234K1ZI", Udyam: "UDYAM-KA-03-0012345", IEC: "ABCPS1234K",
		AadhaarRef: "DL-REF-1001", ConsentGiven: true, ConsentAt: time.Now(),
	}
}

func check(t *testing.T, res *model.Result, id string, want model.CheckStatus) {
	t.Helper()
	for _, c := range res.Checks {
		if c.ID == id {
			if c.Status != want {
				t.Errorf("check %s = %s (%s), want %s", id, c.Status, c.Message, want)
			}
			return
		}
	}
	t.Errorf("check %s not found", id)
}

func TestDecisions(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*model.SellerInput)
		want   model.Decision
		check  string
		status model.CheckStatus
	}{
		{"clean proprietorship", func(*model.SellerInput) {}, model.DecisionApprove, "name.aadhaar_vs_pan", model.CheckPass},
		{"company, name abbreviated", func(in *model.SellerInput) {
			*in = model.SellerInput{
				EntityType: model.Company, BusinessName: "M/s Nimbus Retail Pvt. Ltd.", ApplicantName: "Priya Mehta",
				StateCode: "27", BusinessPAN: "AAKCN5678M", PersonalPAN: "BQWPM4321L", GSTIN: "27AAKCN5678M1ZK",
				AadhaarRef: "DL-REF-2001", ConsentGiven: true,
			}
		}, model.DecisionApprove, "name.declared_business", model.CheckPass},
		{"GST cancelled", func(in *model.SellerInput) {
			*in = model.SellerInput{
				EntityType: model.Proprietorship, BusinessName: "Gupta Traders", ApplicantName: "Suresh Gupta",
				BusinessPAN: "CDEPG2468H", PersonalPAN: "CDEPG2468H", GSTIN: "07CDEPG2468H1ZL",
				AadhaarRef: "DL-REF-3001", ConsentGiven: true,
			}
		}, model.DecisionReject, "registry.gst", model.CheckFail},
		{"Aadhaar name mismatch", func(in *model.SellerInput) {
			*in = model.SellerInput{
				EntityType: model.Proprietorship, BusinessName: "Rao Fashions", ApplicantName: "Anil Rao",
				BusinessPAN: "FGHPR1357Q", PersonalPAN: "FGHPR1357Q", GSTIN: "36FGHPR1357Q1ZK",
				AadhaarRef: "DL-REF-4001", ConsentGiven: true,
			}
		}, model.DecisionManual, "name.aadhaar_vs_pan", model.CheckFail},
		{"DigiLocker outage goes to manual, not reject", func(in *model.SellerInput) { in.AadhaarRef = "DL-REF-TIMEOUT" },
			model.DecisionManual, "registry.aadhaar", model.CheckError},
		{"GSTIN typo caught offline", func(in *model.SellerInput) { in.GSTIN = "29ABCPS1234K1ZJ" },
			model.DecisionReject, "format.gstin", model.CheckFail},
		{"GSTIN belongs to another PAN", func(in *model.SellerInput) { in.GSTIN = "27AAKCN5678M1ZK" },
			model.DecisionReject, "cross.gstin_pan", model.CheckFail},
		{"unknown PAN", func(in *model.SellerInput) {
			in.BusinessPAN, in.PersonalPAN, in.IEC, in.Udyam = "ZZZPZ9999Z", "ZZZPZ9999Z", "", ""
			in.GSTIN = provider.GSTIN("29", "ZZZPZ9999Z")
		}, model.DecisionReject, "registry.business_pan", model.CheckFail},
		{"declared state differs from GST state", func(in *model.SellerInput) { in.StateCode = "27" },
			model.DecisionManual, "cross.state", model.CheckFail},
		{"wrong entity type", func(in *model.SellerInput) { in.EntityType = model.Company },
			model.DecisionManual, "cross.pan_entity_type", model.CheckFail},
		{"no consent", func(in *model.SellerInput) { in.ConsentGiven = false },
			model.DecisionReject, "consent", model.CheckFail},
	}
	e := engine()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := base()
			c.mutate(&in)
			res := e.Verify(context.Background(), in, Extra{})
			if res.Decision != c.want {
				t.Errorf("decision = %s, want %s; reasons: %v", res.Decision, c.want, res.Reasons)
			}
			check(t, res, c.check, c.status)
		})
	}
}

func TestAadhaarEvidenceIsMasked(t *testing.T) {
	res := engine().Verify(context.Background(), base(), Extra{})
	ev := res.Evidence["aadhaar"].(map[string]string)
	if ev["last4"] != "XXXX-XXXX-4821" {
		t.Errorf("aadhaar evidence not masked: %v", ev)
	}
}

func pdf(text string) []byte {
	return []byte("%PDF-1.4\n1 0 obj << /Length 80 >> stream\nBT (" + text + ") Tj ET\nendstream endobj\n%%EOF")
}

func TestDocuments(t *testing.T) {
	e := engine()
	e.cfg.RequiredDocs = []model.DocType{model.DocGST, model.DocPANBusiness}
	ctx := context.Background()

	good := Extra{Documents: []Document{
		{ID: "d1", Type: model.DocGST, ContentType: "application/pdf", Data: pdf("GSTIN 29ABCPS1234K1ZI Legal Name: RAJESH KUMAR SHARMA")},
		{ID: "d2", Type: model.DocPANBusiness, ContentType: "application/pdf", Data: pdf("Permanent Account Number ABCPS1234K Name: RAJESH KUMAR SHARMA")},
	}}
	if res := e.Verify(ctx, base(), good); res.Decision != model.DecisionApprove {
		t.Errorf("good docs: %s %v", res.Decision, res.Reasons)
	}

	swapped := Extra{Documents: []Document{
		{ID: "d1", Type: model.DocGST, ContentType: "application/pdf", Data: pdf("GSTIN 27AAKCN5678M1ZK Legal Name: NIMBUS RETAIL PRIVATE LIMITED")},
		{ID: "d2", Type: model.DocPANBusiness, ContentType: "application/pdf", Data: pdf("ABCPS1234K Name: RAJESH KUMAR SHARMA"), DuplicateOf: []string{"app_other"}},
	}}
	res := e.Verify(ctx, base(), swapped)
	if res.Decision != model.DecisionManual {
		t.Errorf("swapped docs: %s %v", res.Decision, res.Reasons)
	}
	check(t, res, "doc.gst_certificate.id", model.CheckFail)
	check(t, res, "doc.gst_certificate.name", model.CheckFail)
	check(t, res, "doc.pan_business.duplicate", model.CheckFail)

	res = e.Verify(ctx, base(), Extra{})
	check(t, res, "doc.gst_certificate.missing", model.CheckFail)

	res = e.Verify(ctx, base(), Extra{Documents: []Document{{ID: "d", Type: model.DocGST, Data: pdf("blurry")}}})
	check(t, res, "doc.gst_certificate.id", model.CheckWarn)

	res = e.Verify(ctx, base(), Extra{SameGSTIN: []string{"app_x"}})
	check(t, res, "cross.duplicate_gstin", model.CheckFail)
}
