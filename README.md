# verifiedPOC — automated seller KYC/KYB verification

Verifies PAN, GSTIN, Udyam, IEC and Aadhaar (via DigiLocker) for new seller
registrations and auto-decides **approve / reject / manual_review**. Humans only
see the exceptions.

Go 1.26, standard library only.

```sh
go test ./...
go run ./cmd/server            # PORT=8080 WORKERS=4 by default
curl -XPOST localhost:8080/v1/applications -d @testdata/proprietorship_ok.json
curl localhost:8080/v1/applications/<id>
curl 'localhost:8080/v1/applications?status=manual_review'      # review queue
curl -XPOST localhost:8080/v1/applications/<id>/review \
  -d '{"reviewer":"agent.neha","decision":"approve","note":"verified trade name on call"}'
```

## Pipeline (`internal/verify/engine.go`)

1. **Consent:** required (DPDP Act). Nothing is looked up without it.
2. **Offline format checks:** PAN structure and holder type, GSTIN state code and
   checksum, Udyam, IEC. These catch typos for free before any paid API call.
3. **Structural cross-checks:** GSTIN chars 3–12 == business PAN, PAN holder
   type vs entity type, proprietor PAN == business PAN, GSTIN state vs declared state.
4. **Registry lookups:** run concurrently, with a timeout and exponential-backoff
   retry. "Not found" is definitive. An outage is never treated as a rejection.
5. **Record checks:** PAN/GST/Udyam/IEC status, GST constitution vs entity type,
   PAN–Aadhaar link, IEC registered to the same PAN, and fuzzy name matching across
   PAN, GST (legal and trade name), Aadhaar, Udyam and IEC (`internal/match`).
6. **Decision:** any *hard* fail → reject. Any *soft* fail, warning or source
   error → manual review. Otherwise → approve. Every check, its score and the raw
   registry responses are stored as audit evidence.

## Sample data (mock provider)

| File | Expected |
|---|---|
| `testdata/proprietorship_ok.json` | approved |
| `testdata/company_ok.json` | approved ("Pvt. Ltd." vs "PRIVATE LIMITED") |
| `testdata/gst_cancelled.json` | rejected |
| `testdata/name_mismatch.json` | manual_review |
| any payload with `"aadhaar_ref": "DL-REF-TIMEOUT"` | manual_review (outage) |

## Going to production

- **Provider:** implement `provider.Provider` against your aggregator (Signzy,
  IDfy, Perfios/Karza, Surepass, Cashfree, Digio…) or direct sources (Protean PAN,
  a GSP for GSTN, DigiLocker). Map the vendor's "no record" response to
  `provider.ErrNotFound` and everything else to an error.
- **Store:** implement `store.Store` over Postgres (JSONB for result/evidence).
- **Queue:** replace the in-process channel with a durable queue so restarts
  don't drop jobs.
- **Aadhaar:** the API rejects raw 12-digit numbers. Only DigiLocker/OKYC
  references are accepted, and only the last 4 digits are kept.
- **Tuning:** `verify.Config` holds the name-match thresholds (0.88 auto-pass,
  0.65 floor). Tune them against a week of real manual decisions.
- **Before go-live:** add auth on the API, a retention/purge job, and OCR to
  check that the uploaded document matches the typed number.
