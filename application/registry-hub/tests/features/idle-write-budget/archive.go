package idlewritebudget

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/ben-wangz/registry-hub-tests/features/minimal/cases/support"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

// Field order matches the production batch checksum input. Zero time.Time
// values still encode with omitempty in the production event representation.
type syntheticEvent struct {
	ID             string    `json:"id"`
	OccurredAt     time.Time `json:"occurredAt"`
	Component      string    `json:"component"`
	Operation      string    `json:"operation"`
	Stage          string    `json:"stage"`
	Result         string    `json:"result"`
	RunID          string    `json:"runID"`
	Attempt        uint64    `json:"attempt"`
	AttemptLayer   string    `json:"attemptLayer"`
	StartedAt      time.Time `json:"startedAt"`
	FinishedAt     time.Time `json:"finishedAt"`
	Retryable      bool      `json:"retryable"`
	ErrorClass     string    `json:"errorClass"`
	TimeoutScope   string    `json:"timeoutScope"`
	Responsibility string    `json:"responsibility"`
	NextAttemptAt  time.Time `json:"nextAttemptAt"`
	RecoveredAt    time.Time `json:"recoveredAt"`
}

type syntheticBatch struct {
	SchemaVersion int              `json:"schemaVersion"`
	ID            string           `json:"id"`
	Date          string           `json:"date"`
	ContentSHA256 string           `json:"contentSHA256"`
	CreatedAt     time.Time        `json:"createdAt"`
	Events        []syntheticEvent `json:"events"`
}

func failureBatch(runID string, now time.Time) (syntheticBatch, error) {
	// The partition and its source mod_time must both be past the one-hour quiet period.
	at := now.UTC().Add(-48 * time.Hour).Truncate(time.Second)
	event := syntheticEvent{
		ID: fmt.Sprintf("%x", sha256.Sum256([]byte("qa-archive/"+runID))), OccurredAt: at,
		Component: "qa", Operation: "archive_fixture", Stage: "fixture", Result: "failed", RunID: runID,
		Attempt: 1, AttemptLayer: "source_transition", ErrorClass: "synthetic_failure", TimeoutScope: "unknown", Responsibility: "unknown",
	}
	events := []syntheticEvent{event}
	content, err := json.Marshal(events)
	if err != nil {
		return syntheticBatch{}, err
	}
	contentSHA := fmt.Sprintf("%x", sha256.Sum256(content))
	date := at.Format("20060102")
	idInput, err := json.Marshal([]string{"event-batch", date, contentSHA})
	if err != nil {
		return syntheticBatch{}, err
	}
	return syntheticBatch{2, fmt.Sprintf("%x", sha256.Sum256(idInput)), date, contentSHA, at, events}, nil
}

func runArchive(ctx context.Context, env testkit.CaseContext) error {
	pg, err := openPostgres(ctx, env)
	if err != nil {
		return err
	}
	auth, err := support.ReadAdminCredential(ctx, env)
	if err != nil {
		return err
	}
	batch, err := failureBatch(env.RunID, time.Now())
	if err != nil {
		return err
	}
	raw, err := json.Marshal(batch)
	if err != nil {
		return err
	}
	source := "diagnostics/v2/event-batches/" + batch.Date + "/" + batch.ID + ".json"
	version := "db:" + batch.ID[:32]
	// The test writes only a source batch. The running application creates the manifest and generation.
	statement := fmt.Sprintf(`INSERT INTO registry_hub_state_objects (key,version,mod_time,size,body,metadata_fingerprint)
 VALUES (convert_to(%s,'UTF8'),%s,%d,%d,decode('%x','hex'),'') ON CONFLICT DO NOTHING;`, sqlLiteral(source), sqlLiteral(version), batch.CreatedAt.UnixNano(), len(raw), raw)
	if _, err := pg.sql(ctx, statement); err != nil {
		return err
	}
	archived, err := awaitArchive(ctx, pg, batch)
	if err != nil {
		return err
	}
	// Remove only the exact fixture version after publication so API readback cannot use the raw batch.
	rawAbsent, err := pg.sql(ctx, fmt.Sprintf(`DELETE FROM registry_hub_state_objects WHERE key=convert_to(%s,'UTF8') AND version=%s;
 SELECT NOT EXISTS (SELECT 1 FROM registry_hub_state_objects WHERE key=convert_to(%s,'UTF8'));`, sqlLiteral(source), sqlLiteral(version), sqlLiteral(source)))
	if err != nil {
		return err
	}
	if rawAbsent != "t" {
		return fmt.Errorf("raw synthetic source is still present")
	}
	if err := readArchivedEvent(ctx, env, auth, batch.Events[0]); err != nil {
		return err
	}
	return pass(env, map[string]any{"source": source, "batchID": batch.ID, "eventID": batch.Events[0].ID, "archiveKey": archived, "compactionEnabled": true, "rawSourceAbsent": true})
}

func awaitArchive(ctx context.Context, pg postgres, batch syntheticBatch) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 7*time.Minute)
	defer cancel()
	prefix := "diagnostics/v2/event-archives/" + batch.Date + "/"
	var key string
	err := retry(ctx, 3*time.Second, func() error {
		var manifest struct {
			Batches map[string]struct {
				ArchiveKey, ContentSHA256 string
				Deleted                   bool
			}
			Revision uint64
		}
		if err := pg.object(ctx, prefix+"manifest.json", &manifest); err != nil {
			return err
		}
		loc := manifest.Batches[batch.ID]
		if !strings.HasPrefix(loc.ArchiveKey, prefix+"generations/") || loc.ContentSHA256 != batch.ContentSHA256 || loc.Deleted || manifest.Revision == 0 {
			return fmt.Errorf("compactor has not published batch %s to an archive generation", batch.ID)
		}
		var generation struct {
			Date, Generation string
			Batches          []struct{ Batch syntheticBatch }
		}
		if err := pg.object(ctx, loc.ArchiveKey, &generation); err != nil {
			return err
		}
		if generation.Date != batch.Date || generation.Generation == "" {
			return fmt.Errorf("archive generation is missing or invalid")
		}
		for _, item := range generation.Batches {
			if item.Batch.ID == batch.ID && item.Batch.ContentSHA256 == batch.ContentSHA256 && len(item.Batch.Events) == 1 && item.Batch.Events[0].ID == batch.Events[0].ID {
				key = loc.ArchiveKey
				return nil
			}
		}
		return fmt.Errorf("generation is missing the original synthetic event")
	})
	return key, err
}

func readArchivedEvent(ctx context.Context, env testkit.CaseContext, auth testkit.BasicCredential, event syntheticEvent) error {
	client := testkit.NewHTTPClient(8*time.Second, nil)
	query := url.Values{"runID": {event.RunID}, "result": {"failed"}, "since": {event.OccurredAt.Format(time.RFC3339)}, "before": {event.OccurredAt.Add(time.Second).Format(time.RFC3339)}, "limit": {"25"}}
	for pageNumber := 0; pageNumber < 20; pageNumber++ {
		response, err := adminRead(ctx, client, &auth, env.AdminURL+"/api/v1/events?"+query.Encode())
		if err != nil {
			return err
		}
		var page struct {
			Items      []syntheticEvent
			NextToken  string
			ReadErrors map[string]string
		}
		if err := json.Unmarshal(response, &page); err != nil {
			return err
		}
		if len(page.ReadErrors) > 0 {
			return fmt.Errorf("archive read errors: %v", page.ReadErrors)
		}
		for _, item := range page.Items {
			if item.ID == event.ID && item.Result == event.Result && item.ErrorClass == event.ErrorClass && item.OccurredAt.Equal(event.OccurredAt) {
				return nil
			}
		}
		if page.NextToken == "" || page.NextToken == query.Get("token") {
			break
		}
		query.Set("token", page.NextToken)
	}
	return fmt.Errorf("archived event %s was absent from the filtered API result", event.ID)
}
