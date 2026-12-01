package httpprovider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"verifiedpoc/internal/provider"
)

// fakeVendor emulates an aggregator shaped like config/provider.example.json.
func fakeVendor(t *testing.T, calls *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			json.NewDecoder(r.Body).Decode(&body)
		}
		id, _ := body["id_number"].(string)
		write := func(code int, v any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			json.NewEncoder(w).Encode(v)
		}
		switch {
		case r.URL.Path == "/api/v1/pan/verify" && id == "ABCPS1234K":
			write(200, map[string]any{"success": true, "data": map[string]any{
				"full_name": "RAJESH KUMAR SHARMA", "status": "valid", "category": "person", "aadhaar_linked": true}})
		case r.URL.Path == "/api/v1/pan/verify":
			write(422, map[string]any{"success": false, "message_code": "invalid_id_number"})
		case r.URL.Path == "/api/v1/corporate/gstin" && id == "OUTAGE":
			write(503, map[string]any{"success": false})
		case r.URL.Path == "/api/v1/corporate/gstin":
			write(200, map[string]any{"success": true, "data": map[string]any{
				"legal_name": "RAJESH KUMAR SHARMA", "business_name": "SHARMA ELECTRONICS", "gstin_status": "Active",
				"constitution_of_business": "Proprietorship", "address": "Bengaluru", "date_of_registration": "2021-06-01"}})
		case r.URL.Path == "/api/v1/digilocker/download-aadhaar/REF1" && r.Method == http.MethodGet:
			write(200, map[string]any{"data": map[string]any{"aadhaar_xml_data": map[string]any{
				"full_name": "Rajesh Kumar Sharma", "dob": "1988-04-12", "gender": "M",
				"address": map[string]any{"state": "Karnataka"}, "masked_aadhaar": "XXXX XXXX 4821"}}})
		case r.URL.Path == "/api/v1/digilocker/initialize":
			write(200, map[string]any{"data": map[string]any{"client_id": "REF1", "url": "https://digilocker.example/x"}})
		case r.URL.Path == "/api/v1/ocr/pan":
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Errorf("multipart: %v", err)
			}
			f, _, err := r.FormFile("file")
			if err != nil {
				t.Errorf("file field: %v", err)
				return
			}
			b, _ := io.ReadAll(f)
			if string(b) != "IMG" {
				t.Errorf("file contents %q", b)
			}
			write(200, map[string]any{"data": map[string]any{"pan_number": "abcps 1234k", "name": "RAJESH KUMAR SHARMA", "confidence": 0.97}})
		default:
			write(404, map[string]any{"message_code": "not_found"})
		}
	}))
}

func client(t *testing.T, url string) *Client {
	t.Helper()
	b, err := os.ReadFile("../../../config/provider.example.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.BaseURL = url
	t.Setenv("PROVIDER_TOKEN", "test-token")
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestExampleConfigAgainstFakeVendor(t *testing.T) {
	var calls atomic.Int32
	srv := fakeVendor(t, &calls)
	defer srv.Close()
	c := client(t, srv.URL)
	ctx := context.Background()

	pan, err := c.PAN(ctx, "ABCPS1234K")
	if err != nil || pan.Name != "RAJESH KUMAR SHARMA" || pan.Status != "VALID" || !pan.AadhaarLinked {
		t.Fatalf("PAN = %+v, %v", pan, err)
	}

	if _, err := c.PAN(ctx, "ZZZPZ9999Z"); !errors.Is(err, provider.ErrNotFound) {
		t.Errorf("unknown PAN err = %v, want ErrNotFound", err)
	}

	gst, err := c.GST(ctx, "29ABCPS1234K1ZI")
	if err != nil || gst.TradeName != "SHARMA ELECTRONICS" || gst.StateCode != "29" || gst.Status != "Active" {
		t.Fatalf("GST = %+v, %v", gst, err)
	}

	if _, err := c.GST(ctx, "OUTAGE"); err == nil || errors.Is(err, provider.ErrNotFound) || errors.Is(err, provider.ErrRejected) {
		t.Errorf("503 should be a transient error, got %v", err)
	}

	s, err := c.StartDigiLocker(ctx, "https://seller.example/done")
	if err != nil || s.Ref != "REF1" {
		t.Fatalf("DigiLocker = %+v, %v", s, err)
	}
	a, err := c.Aadhaar(ctx, s.Ref)
	if err != nil || a.Name != "Rajesh Kumar Sharma" || a.Last4 != "4821" || a.State != "Karnataka" {
		t.Fatalf("Aadhaar = %+v, %v", a, err)
	}

	o, err := c.OCR(ctx, "pan_business", "image/png", []byte("IMG"))
	if err != nil || o.IDNumber != "ABCPS1234K" || o.Confidence != 0.97 {
		t.Fatalf("OCR = %+v, %v", o, err)
	}
}

func TestBadTokenIsRejectedNotRetryable(t *testing.T) {
	var calls atomic.Int32
	srv := fakeVendor(t, &calls)
	defer srv.Close()
	c := client(t, srv.URL)
	c.token = "wrong"
	if _, err := c.PAN(context.Background(), "ABCPS1234K"); !errors.Is(err, provider.ErrRejected) {
		t.Errorf("err = %v, want ErrRejected", err)
	}
}

func TestLast4(t *testing.T) {
	for in, want := range map[string]string{"XXXX XXXX 4821": "4821", "xxxxxxxx1234": "1234", "": "", "12": ""} {
		if got := last4(in); got != want {
			t.Errorf("last4(%q) = %q", in, got)
		}
	}
}
