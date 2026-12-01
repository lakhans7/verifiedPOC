// Package retention purges personal data from decided applications after a
// configured period (DPDP Act: keep personal data only as long as needed).
// It deletes uploaded files and registry evidence, masks identifiers and
// strips names from check messages, keeping the decision, check outcomes and
// the audit trail.
package retention

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"verifiedpoc/internal/blob"
	"verifiedpoc/internal/model"
	"verifiedpoc/internal/store"
)

type Service struct {
	Store    store.Store
	Blobs    blob.Store
	After    time.Duration // purge applications decided longer ago than this
	Interval time.Duration // how often to run
}

func (s *Service) Run(ctx context.Context) {
	if s.After <= 0 {
		return
	}
	t := time.NewTicker(s.Interval)
	defer t.Stop()
	for {
		if n, err := s.Once(ctx); err != nil {
			slog.Error("retention", "err", err)
		} else if n > 0 {
			slog.Info("retention purged applications", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Service) Once(ctx context.Context) (int, error) {
	ids, err := s.Store.PurgeCandidates(ctx, time.Now().Add(-s.After), 500)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		if err := s.purge(ctx, id); err != nil {
			slog.Error("purge", "id", id, "err", err)
			continue
		}
		n++
	}
	return n, nil
}

func (s *Service) purge(ctx context.Context, id string) error {
	docs, err := s.Store.DeleteDocuments(ctx, id)
	if err != nil {
		return err
	}
	for _, d := range docs {
		if err := s.Blobs.Delete(ctx, d.BlobKey); err != nil {
			return err
		}
	}
	_, err = s.Store.Update(ctx, id, func(a *model.Application) error {
		Redact(a)
		now := time.Now().UTC()
		a.PurgedAt = &now
		a.AddEvent("purged", "personal data purged (%d documents deleted)", len(docs))
		return nil
	})
	return err
}

func maskID(s string) string {
	if len(s) <= 4 {
		return strings.Repeat("*", len(s))
	}
	return s[:2] + strings.Repeat("*", len(s)-4) + s[len(s)-2:]
}

// Redact removes personal data in place. GSTIN and business name are public
// registry data and are kept so the record stays identifiable.
func Redact(a *model.Application) {
	in := &a.Input
	in.ApplicantName = ""
	in.BusinessPAN = maskID(in.BusinessPAN)
	in.PersonalPAN = maskID(in.PersonalPAN)
	in.Udyam = maskID(in.Udyam)
	in.IEC = maskID(in.IEC)
	in.AadhaarRef = ""
	in.ConsentIP = ""
	if a.Result != nil {
		a.Result.Evidence = nil
		for i := range a.Result.Checks {
			a.Result.Checks[i].Message = "[purged]"
		}
		for i, r := range a.Result.Reasons {
			a.Result.Reasons[i] = strings.SplitN(r, ":", 2)[0]
		}
	}
	if a.Review != nil {
		a.Review.Note = "[purged]"
	}
}
