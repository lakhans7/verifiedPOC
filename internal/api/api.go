// Package api exposes the HTTP interface.
//
//	POST /v1/applications               submit a seller for verification (202)
//	GET  /v1/applications/{id}          status, checks, evidence, audit events
//	GET  /v1/applications?status=...    list (e.g. status=manual_review = review queue)
//	POST /v1/applications/{id}/review   human decision on a manual_review item
//	GET  /healthz
package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"verifiedpoc/internal/model"
	"verifiedpoc/internal/store"
	"verifiedpoc/internal/validate"
	"verifiedpoc/internal/worker"
)

type Server struct {
	store store.Store
	pool  *worker.Pool
}

func New(s store.Store, p *worker.Pool) *Server { return &Server{store: s, pool: p} }

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("POST /v1/applications", s.create)
	mux.HandleFunc("GET /v1/applications", s.list)
	mux.HandleFunc("GET /v1/applications/{id}", s.get)
	mux.HandleFunc("POST /v1/applications/{id}/review", s.review)
	return mux
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	var in model.SellerInput
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	in.BusinessPAN = validate.Clean(in.BusinessPAN)
	in.PersonalPAN = validate.Clean(in.PersonalPAN)
	in.GSTIN = validate.Clean(in.GSTIN)
	in.Udyam = validate.Clean(in.Udyam)
	in.IEC = validate.Clean(in.IEC)
	in.StateCode = strings.TrimSpace(in.StateCode)
	in.AadhaarRef = strings.TrimSpace(in.AadhaarRef)
	if in.EntityType == model.Proprietorship && in.PersonalPAN == "" {
		in.PersonalPAN = in.BusinessPAN
	}

	switch {
	case !in.EntityType.Valid():
		writeErr(w, http.StatusBadRequest, "entity_type must be one of proprietorship, partnership, llp, company")
		return
	case validate.LooksLikeAadhaar(in.AadhaarRef):
		writeErr(w, http.StatusBadRequest, "aadhaar_ref must be a DigiLocker/OKYC reference — never send the raw Aadhaar number")
		return
	case !in.ConsentGiven:
		writeErr(w, http.StatusBadRequest, "consent_given must be true before verification")
		return
	}
	if in.ConsentAt.IsZero() {
		in.ConsentAt = time.Now().UTC()
	}
	if in.ConsentIP == "" {
		in.ConsentIP, _, _ = net.SplitHostPort(r.RemoteAddr)
	}

	now := time.Now().UTC()
	app := &model.Application{
		ID: newID(), Status: model.StatusPending, Input: in, CreatedAt: now, UpdatedAt: now,
		Events: []model.Event{{At: now, Type: "submitted", Message: "application received"}},
	}
	if err := s.store.Create(r.Context(), app); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !s.pool.Enqueue(app.ID) {
		writeErr(w, http.StatusServiceUnavailable, "verification queue full, retry later")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"id": app.ID, "status": string(app.Status)})
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	app, err := s.store.Get(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, app)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	apps, err := s.store.List(r.Context(), model.AppStatus(r.URL.Query().Get("status")))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	type row struct {
		ID           string           `json:"id"`
		Status       model.AppStatus  `json:"status"`
		BusinessName string           `json:"business_name"`
		Decision     model.Decision   `json:"decision,omitempty"`
		Reasons      []string         `json:"reasons,omitempty"`
		CreatedAt    time.Time        `json:"created_at"`
		EntityType   model.EntityType `json:"entity_type"`
	}
	out := make([]row, 0, len(apps))
	for _, a := range apps {
		rw := row{ID: a.ID, Status: a.Status, BusinessName: a.Input.BusinessName, CreatedAt: a.CreatedAt, EntityType: a.Input.EntityType}
		if a.Result != nil {
			rw.Decision, rw.Reasons = a.Result.Decision, a.Result.Reasons
		}
		out = append(out, rw)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) review(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reviewer string         `json:"reviewer"`
		Decision model.Decision `json:"decision"`
		Note     string         `json:"note"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if body.Reviewer == "" || (body.Decision != model.DecisionApprove && body.Decision != model.DecisionReject) {
		writeErr(w, http.StatusBadRequest, "reviewer is required and decision must be approve or reject")
		return
	}

	errConflict := errors.New("conflict")
	app, err := s.store.Update(r.Context(), r.PathValue("id"), func(a *model.Application) error {
		if a.Status != model.StatusManualReview {
			return fmt.Errorf("%w: application is %s, not manual_review", errConflict, a.Status)
		}
		now := time.Now().UTC()
		a.Review = &model.Review{Reviewer: body.Reviewer, Decision: body.Decision, Note: body.Note, DecidedAt: now}
		a.Status = model.StatusRejected
		if body.Decision == model.DecisionApprove {
			a.Status = model.StatusApproved
		}
		a.UpdatedAt = now
		a.Events = append(a.Events, model.Event{At: now, Type: "manual_decision", Message: fmt.Sprintf("%s by %s: %s", body.Decision, body.Reviewer, body.Note)})
		return nil
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, errConflict):
		writeErr(w, http.StatusConflict, err.Error())
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err.Error())
	default:
		writeJSON(w, http.StatusOK, app)
	}
}

func newID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return "app_" + hex.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
