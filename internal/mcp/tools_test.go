package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/mirceanton/streamarr/internal/db"
	"github.com/mirceanton/streamarr/internal/models"
)

// newMediaFile sets up a fresh database holding one file with a video stream at
// index 0, an untagged audio stream at index 1 and a subtitle stream at index 2.
// No job processor runs, so jobs stay pending until a test changes them.
func newMediaFile(t *testing.T) int64 {
	t.Helper()
	dir := t.TempDir()
	if err := db.Init(filepath.Join(dir, "streamarr.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)

	rootID, err := db.CreateLibraryRoot("movies", dir, "movies")
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.UpsertMediaFile(&models.MediaFile{
		LibraryRootID: rootID,
		Path:          filepath.Join(dir, "movie.mkv"),
		Filename:      "movie.mkv",
		ScannedAt:     time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.InsertAudioTrack(&models.AudioTrack{MediaFileID: id, StreamIndex: 1, Language: "und"}); err != nil {
		t.Fatal(err)
	}
	if err := db.InsertSubtitleTrack(&models.SubtitleTrack{MediaFileID: id, StreamIndex: 2}); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestTriggerTrackJobSetLanguage(t *testing.T) {
	id := newMediaFile(t)

	_, out, err := triggerTrackJob(context.Background(), nil, TriggerTrackJobInput{
		MediaFileID: id,
		Operations:  []TrackOperation{{Type: "set_language", StreamIndex: 1, Language: " ENG "}},
	})
	if err != nil {
		t.Fatal(err)
	}

	job, err := db.GetJob(out.JobID)
	if err != nil {
		t.Fatal(err)
	}
	var ops []models.Operation
	if err := json.Unmarshal([]byte(job.Operations), &ops); err != nil {
		t.Fatal(err)
	}
	want := models.Operation{Type: "set_language", StreamIndex: 1, Language: "eng"}
	if len(ops) != 1 || ops[0] != want {
		t.Fatalf("operations = %+v, want [%+v]", ops, want)
	}
}

func TestTriggerTrackJobSetLanguageRejected(t *testing.T) {
	op := func(stream int, lang string) TrackOperation {
		return TrackOperation{Type: "set_language", StreamIndex: stream, Language: lang}
	}
	tests := map[string][]TrackOperation{
		"missing language":   {op(1, "")},
		"two-letter code":    {op(1, "en")},
		"language name":      {op(1, "english")},
		"not a code":         {op(1, "e=g")},
		"undetermined":       {op(1, "und")},
		"video stream":       {op(0, "eng")},
		"subtitle stream":    {op(2, "eng")},
		"unknown stream":     {op(9, "eng")},
		"same stream twice":  {op(1, "eng"), op(1, "fra")},
		"one valid, one not": {op(1, "eng"), op(9, "eng")},
	}
	for name, ops := range tests {
		t.Run(name, func(t *testing.T) {
			id := newMediaFile(t)
			_, _, err := triggerTrackJob(context.Background(), nil, TriggerTrackJobInput{MediaFileID: id, Operations: ops})
			if err == nil {
				t.Fatal("expected an error")
			}
			if pending, err := db.HasPendingJob(id); err != nil || pending {
				t.Fatalf("pending job = %v, err = %v; want no job", pending, err)
			}
		})
	}
}

func TestTriggerTrackJobSetLanguageRejectsAVI(t *testing.T) {
	id := newMediaFile(t)
	if _, err := db.DB.Exec(`UPDATE media_files SET path = 'movie.AVI' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	_, _, err := triggerTrackJob(context.Background(), nil, TriggerTrackJobInput{
		MediaFileID: id,
		Operations:  []TrackOperation{{Type: "set_language", StreamIndex: 1, Language: "eng"}},
	})
	if err == nil {
		t.Fatal("expected an error")
	}
}

func newJob(t *testing.T) int64 {
	t.Helper()
	jobID, err := db.CreateJob(newMediaFile(t), []models.Operation{{Type: "set_language", StreamIndex: 1, Language: "eng"}})
	if err != nil {
		t.Fatal(err)
	}
	return jobID
}

func jobStatus(ctx context.Context, jobID int64, wait int) (GetJobStatusOutput, time.Duration, error) {
	start := time.Now()
	_, out, err := getJobStatus(ctx, nil, GetJobStatusInput{JobID: jobID, WaitSeconds: wait})
	return out, time.Since(start), err
}

func TestGetJobStatusWithoutWaitReturnsImmediately(t *testing.T) {
	out, elapsed, err := jobStatus(context.Background(), newJob(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != "pending" || elapsed >= jobPollInterval {
		t.Fatalf("status = %q after %s, want pending immediately", out.Status, elapsed)
	}
}

func TestGetJobStatusWaitsForTheJobToFinish(t *testing.T) {
	for _, status := range []string{"done", "failed"} {
		t.Run(status, func(t *testing.T) {
			jobID := newJob(t)
			updated := make(chan error, 1)
			time.AfterFunc(100*time.Millisecond, func() { updated <- db.UpdateJobStatus(jobID, status) })

			// A value far above the cap must not overflow into no wait at all.
			out, elapsed, err := jobStatus(context.Background(), jobID, math.MaxInt)
			if err != nil {
				t.Fatal(err)
			}
			if err := <-updated; err != nil {
				t.Fatal(err)
			}
			if out.Status != status || elapsed > 5*time.Second {
				t.Fatalf("status = %q after %s, want %q shortly after the update", out.Status, elapsed, status)
			}
		})
	}
}

func TestGetJobStatusWaitTimesOut(t *testing.T) {
	out, elapsed, err := jobStatus(context.Background(), newJob(t), 1)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != "pending" || elapsed < time.Second || elapsed > 5*time.Second {
		t.Fatalf("status = %q after %s, want pending after about 1s", out.Status, elapsed)
	}
}

func TestGetJobStatusStopsWaitingWhenCanceled(t *testing.T) {
	jobID := newJob(t)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, elapsed, err := jobStatus(ctx, jobID, 60)
	if !errors.Is(err, context.DeadlineExceeded) || elapsed > 5*time.Second {
		t.Fatalf("err = %v after %s, want the context error promptly", err, elapsed)
	}
}

func TestGetJobStatusErrors(t *testing.T) {
	jobID := newJob(t)
	if _, _, err := jobStatus(context.Background(), jobID, -1); err == nil {
		t.Error("negative wait_seconds: expected an error")
	}
	if _, elapsed, err := jobStatus(context.Background(), jobID+1, 60); err == nil || elapsed > 5*time.Second {
		t.Errorf("unknown job: err = %v after %s, want an immediate error", err, elapsed)
	}
}
