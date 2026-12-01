// Package httpprovider is a provider.Provider for any REST KYC aggregator.
// Endpoints, auth, request bodies and response field paths come from a JSON
// config file, so wiring a vendor (or switching vendors) is a config change.
// See config/provider.example.json.
package httpprovider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"time"

	"verifiedpoc/internal/provider"
)

type Config struct {
	BaseURL   string              `json:"base_url"`
	Auth      Auth                `json:"auth"`
	Timeout   Duration            `json:"timeout"`
	NotFound  Rule                `json:"not_found"`
	Endpoints map[string]Endpoint `json:"endpoints"`
}

type Auth struct {
	Header   string            `json:"header"`    // e.g. "Authorization"
	Prefix   string            `json:"prefix"`    // e.g. "Bearer "
	TokenEnv string            `json:"token_env"` // env var holding the secret
	Extra    map[string]string `json:"extra_headers,omitempty"`
}

// Rule matches a response. It matches if the HTTP status is listed, or if the
// value at Field (case-insensitive) is one of Values.
type Rule struct {
	HTTPStatus []int    `json:"http_status,omitempty"`
	Field      string   `json:"field,omitempty"`
	Values     []string `json:"values,omitempty"`
}

func (r *Rule) empty() bool { return r == nil || (len(r.HTTPStatus) == 0 && r.Field == "") }

func (r *Rule) match(status int, body any) bool {
	if r.empty() {
		return false
	}
	for _, s := range r.HTTPStatus {
		if s == status {
			return true
		}
	}
	if r.Field != "" {
		v := strings.ToLower(str(lookup(body, r.Field)))
		for _, want := range r.Values {
			if v == strings.ToLower(want) {
				return true
			}
		}
	}
	return false
}

type Endpoint struct {
	Method    string            `json:"method"` // default POST
	Path      string            `json:"path"`   // may contain {{id}}
	Body      map[string]any    `json:"body,omitempty"`
	Multipart *Multipart        `json:"multipart,omitempty"`
	Success   *Rule             `json:"success,omitempty"`   // if set, a 2xx must also match this
	NotFound  *Rule             `json:"not_found,omitempty"` // overrides the global rule
	Fields    map[string]Field  `json:"fields"`
	Query     map[string]string `json:"query,omitempty"`
}

type Multipart struct {
	FileField string            `json:"file_field"`
	Fields    map[string]string `json:"fields,omitempty"`
}

// Field is a dot path into the response ("data.address.0.state"), with an
// optional value map for normalising vendor statuses. It unmarshals from a
// plain string or from {"path": ..., "map": {...}, "default": ...}.
type Field struct {
	Path    string            `json:"path"`
	Map     map[string]string `json:"map,omitempty"`
	Default string            `json:"default,omitempty"`
}

func (f *Field) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		f.Path = s
		return nil
	}
	type plain Field
	return json.Unmarshal(b, (*plain)(f))
}

type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	*d = Duration(v)
	return err
}

type Client struct {
	cfg   Config
	token string
	http  *http.Client
}

func Load(path string) (*Client, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return New(cfg)
}

func New(cfg Config) (*Client, error) {
	if cfg.BaseURL == "" {
		return nil, errors.New("httpprovider: base_url is required")
	}
	for _, need := range []string{"pan", "gst", "aadhaar"} {
		if _, ok := cfg.Endpoints[need]; !ok {
			return nil, fmt.Errorf("httpprovider: endpoint %q is required", need)
		}
	}
	c := &Client{cfg: cfg, http: &http.Client{Timeout: time.Duration(cfg.Timeout)}}
	if c.http.Timeout == 0 {
		c.http.Timeout = 20 * time.Second
	}
	if cfg.Auth.TokenEnv != "" {
		c.token = os.Getenv(cfg.Auth.TokenEnv)
		if c.token == "" {
			return nil, fmt.Errorf("httpprovider: env %s is empty", cfg.Auth.TokenEnv)
		}
	}
	return c, nil
}

// resp is a decoded response plus the endpoint field map.
type resp struct {
	body   any
	fields map[string]Field
}

func (r resp) s(name string) string {
	f, ok := r.fields[name]
	if !ok {
		return ""
	}
	v := str(lookup(r.body, f.Path))
	if f.Map != nil {
		for k, mapped := range f.Map {
			if strings.EqualFold(k, v) {
				return mapped
			}
		}
	}
	if v == "" {
		return f.Default
	}
	return v
}

func (r resp) b(name string) bool {
	switch strings.ToLower(r.s(name)) {
	case "true", "y", "yes", "1", "linked", "active", "valid":
		return true
	}
	return false
}

func (c *Client) endpoint(names ...string) (string, Endpoint, error) {
	for _, n := range names {
		if ep, ok := c.cfg.Endpoints[n]; ok {
			return n, ep, nil
		}
	}
	return "", Endpoint{}, fmt.Errorf("%w: endpoint %q not configured", provider.ErrRejected, names[0])
}

func subst(s string, vars map[string]string) string {
	for k, v := range vars {
		s = strings.ReplaceAll(s, "{{"+k+"}}", v)
	}
	return s
}

func substAny(v any, vars map[string]string) any {
	switch t := v.(type) {
	case string:
		return subst(t, vars)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[k] = substAny(x, vars)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = substAny(x, vars)
		}
		return out
	}
	return v
}

type file struct {
	name, contentType string
	data              []byte
}

func (c *Client) do(ctx context.Context, name string, ep Endpoint, vars map[string]string, f *file) (resp, error) {
	method := ep.Method
	if method == "" {
		method = http.MethodPost
	}
	url := strings.TrimRight(c.cfg.BaseURL, "/") + subst(ep.Path, vars)
	if len(ep.Query) > 0 {
		q := make([]string, 0, len(ep.Query))
		for k, v := range ep.Query {
			q = append(q, k+"="+subst(v, vars))
		}
		url += "?" + strings.Join(q, "&")
	}

	var body io.Reader
	contentType := ""
	switch {
	case ep.Multipart != nil:
		if f == nil {
			return resp{}, fmt.Errorf("%w: %s needs a file", provider.ErrRejected, name)
		}
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		for k, v := range ep.Multipart.Fields {
			mw.WriteField(k, subst(v, vars))
		}
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, ep.Multipart.FileField, f.name))
		h.Set("Content-Type", f.contentType)
		w, err := mw.CreatePart(h)
		if err != nil {
			return resp{}, err
		}
		w.Write(f.data)
		mw.Close()
		body, contentType = &buf, mw.FormDataContentType()
	case ep.Body != nil:
		b, err := json.Marshal(substAny(map[string]any(ep.Body), vars))
		if err != nil {
			return resp{}, err
		}
		body, contentType = bytes.NewReader(b), "application/json"
	}

	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return resp{}, fmt.Errorf("%w: %v", provider.ErrRejected, err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	if c.cfg.Auth.Header != "" {
		req.Header.Set(c.cfg.Auth.Header, c.cfg.Auth.Prefix+c.token)
	}
	for k, v := range c.cfg.Auth.Extra {
		req.Header.Set(k, os.ExpandEnv(v))
	}

	res, err := c.http.Do(req)
	if err != nil {
		return resp{}, fmt.Errorf("%s: %w", name, err) // transient: retried
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return resp{}, fmt.Errorf("%s: read body: %w", name, err)
	}
	var decoded any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &decoded); err != nil && res.StatusCode < 300 {
			return resp{}, fmt.Errorf("%s: non-JSON response (HTTP %d)", name, res.StatusCode)
		}
	}

	nf := ep.NotFound
	if nf.empty() {
		nf = &c.cfg.NotFound
	}
	switch {
	case nf.match(res.StatusCode, decoded):
		return resp{}, provider.ErrNotFound
	case res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500:
		return resp{}, fmt.Errorf("%s: HTTP %d", name, res.StatusCode) // transient
	case res.StatusCode >= 400:
		return resp{}, fmt.Errorf("%w: %s: HTTP %d", provider.ErrRejected, name, res.StatusCode)
	case ep.Success != nil && !ep.Success.match(res.StatusCode, decoded):
		return resp{}, fmt.Errorf("%s: response did not match success rule", name)
	}
	return resp{body: decoded, fields: ep.Fields}, nil
}

func (c *Client) call(ctx context.Context, vars map[string]string, f *file, names ...string) (resp, error) {
	name, ep, err := c.endpoint(names...)
	if err != nil {
		return resp{}, err
	}
	return c.do(ctx, name, ep, vars, f)
}

func (c *Client) PAN(ctx context.Context, pan string) (*provider.PANRecord, error) {
	r, err := c.call(ctx, map[string]string{"id": pan}, nil, "pan")
	if err != nil {
		return nil, err
	}
	return &provider.PANRecord{PAN: pan, Name: r.s("name"), Status: r.s("status"), Category: r.s("category"), AadhaarLinked: r.b("aadhaar_linked")}, nil
}

func (c *Client) GST(ctx context.Context, gstin string) (*provider.GSTRecord, error) {
	r, err := c.call(ctx, map[string]string{"id": gstin}, nil, "gst")
	if err != nil {
		return nil, err
	}
	state := r.s("state_code")
	if state == "" && len(gstin) >= 2 {
		state = gstin[:2]
	}
	return &provider.GSTRecord{
		GSTIN: gstin, LegalName: r.s("legal_name"), TradeName: r.s("trade_name"), Status: r.s("status"),
		Constitution: r.s("constitution"), StateCode: state, Address: r.s("address"), RegisteredOn: r.s("registered_on"),
	}, nil
}

func (c *Client) Udyam(ctx context.Context, n string) (*provider.UdyamRecord, error) {
	r, err := c.call(ctx, map[string]string{"id": n}, nil, "udyam")
	if err != nil {
		return nil, err
	}
	return &provider.UdyamRecord{Number: n, EnterpriseName: r.s("enterprise_name"), Type: r.s("type"), Status: r.s("status"), State: r.s("state"), MajorActivity: r.s("major_activity")}, nil
}

func (c *Client) IEC(ctx context.Context, iec string) (*provider.IECRecord, error) {
	r, err := c.call(ctx, map[string]string{"id": iec}, nil, "iec")
	if err != nil {
		return nil, err
	}
	return &provider.IECRecord{IEC: iec, FirmName: r.s("firm_name"), PAN: strings.ToUpper(r.s("pan")), Status: r.s("status")}, nil
}

func (c *Client) Aadhaar(ctx context.Context, ref string) (*provider.AadhaarRecord, error) {
	r, err := c.call(ctx, map[string]string{"id": ref}, nil, "aadhaar")
	if err != nil {
		return nil, err
	}
	return &provider.AadhaarRecord{RefID: ref, Name: r.s("name"), DOB: r.s("dob"), Gender: r.s("gender"), State: r.s("state"), Last4: last4(r.s("aadhaar_number"))}, nil
}

func (c *Client) OCR(ctx context.Context, docType, contentType string, data []byte) (*provider.OCRResult, error) {
	vars := map[string]string{"doc_type": docType}
	r, err := c.call(ctx, vars, &file{name: docType + ext(contentType), contentType: contentType, data: data}, "ocr."+docType, "ocr")
	if err != nil {
		return nil, err
	}
	conf, _ := strconv.ParseFloat(r.s("confidence"), 64)
	return &provider.OCRResult{DocType: docType, IDNumber: strings.ToUpper(strings.ReplaceAll(r.s("id_number"), " ", "")), Name: r.s("name"), Confidence: conf}, nil
}

func (c *Client) StartDigiLocker(ctx context.Context, redirectURL string) (*provider.DigiLockerSession, error) {
	r, err := c.call(ctx, map[string]string{"redirect_url": redirectURL}, nil, "digilocker_init")
	if err != nil {
		return nil, err
	}
	s := &provider.DigiLockerSession{Ref: r.s("ref"), URL: r.s("url")}
	if s.Ref == "" || s.URL == "" {
		return nil, errors.New("digilocker_init: response missing ref or url")
	}
	return s, nil
}

// last4 keeps only the final 4 digits, whatever the vendor returns
// ("XXXX XXXX 1234", "xxxxxxxx1234"…). A full number is never retained.
func last4(s string) string {
	var d []byte
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			d = append(d, s[i])
		}
	}
	if len(d) < 4 {
		return ""
	}
	return string(d[len(d)-4:])
}

func ext(ct string) string {
	switch ct {
	case "application/pdf":
		return ".pdf"
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	}
	return ""
}

// lookup walks a dot path through decoded JSON; numeric segments index arrays.
func lookup(v any, path string) any {
	if path == "" {
		return nil
	}
	for _, seg := range strings.Split(path, ".") {
		switch t := v.(type) {
		case map[string]any:
			v = t[seg]
		case []any:
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(t) {
				return nil
			}
			v = t[i]
		default:
			return nil
		}
	}
	return v
}

func str(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(t)
	case bool:
		return strconv.FormatBool(t)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case []any:
		parts := make([]string, 0, len(t))
		for _, x := range t {
			if s := str(x); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ", ")
	case map[string]any:
		b, _ := json.Marshal(t)
		return string(b)
	}
	return fmt.Sprint(v)
}
