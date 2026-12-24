package processor

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mirceanton/streamarr/internal/db"
	"github.com/mirceanton/streamarr/internal/models"
	"github.com/mirceanton/streamarr/internal/scanner"
)

// TestSetLanguageJob runs a set_language job against real media files.
func TestSetLanguageJob(t *testing.T) {
	requireFFmpeg(t)

	for _, ext := range []string{"mkv", "mp4"} {
		t.Run(ext, func(t *testing.T) {
			path, mediaID, job := runSetLanguageJob(t, ext, "eng")
			if job.Status != "done" {
				t.Fatalf("status = %q, error = %q", job.Status, job.Error)
			}
			audio, _, err := scanner.Probe(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(audio) != 1 || audio[0].Language != "eng" || audio[0].Codec != "aac" {
				t.Fatalf("audio tracks = %+v, want one aac track tagged eng", audio)
			}
			mf, err := db.GetMediaFile(mediaID)
			if err != nil {
				t.Fatal(err)
			}
			if mf.NeedsAttention {
				t.Fatalf("file still needs attention: %q", mf.AttentionReasons)
			}
			if _, err := os.Stat(path + ".tmp." + ext); !os.IsNotExist(err) {
				t.Fatalf("temp file left behind: %v", err)
			}
		})
	}
}

// TestSetLanguageJobDroppedTag covers a container that accepts the remux but
// silently drops the tag: MOV has no code for "deu".
func TestSetLanguageJobDroppedTag(t *testing.T) {
	requireFFmpeg(t)

	var original []byte
	path, _, job := runSetLanguageJob(t, "mov", "deu", func(path string) {
		var err error
		if original, err = os.ReadFile(path); err != nil {
			t.Fatal(err)
		}
	})
	if job.Status != "failed" || !strings.Contains(job.Error, `did not keep language "deu"`) {
		t.Fatalf("status = %q, error = %q, want a failure about the dropped tag", job.Status, job.Error)
	}
	current, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(current, original) {
		t.Fatal("original file was modified")
	}
	if _, err := os.Stat(path + ".tmp.mov"); !os.IsNotExist(err) {
		t.Fatalf("temp file left behind: %v", err)
	}
}

func requireFFmpeg(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
}

// runSetLanguageJob generates a media file with one untagged audio track, then
// runs a job tagging it with lang. The before hooks run ahead of the job.
func runSetLanguageJob(t *testing.T, ext, lang string, before ...func(path string)) (string, int64, *models.Job) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "movie."+ext)
	gen := exec.Command("ffmpeg",
		"-f", "lavfi", "-i", "color=size=64x64:duration=1",
		"-f", "lavfi", "-i", "sine=duration=1",
		"-c:v", "mpeg4", "-c:a", "aac", path)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate media: %v\n%s", err, out)
	}

	if err := db.Init(filepath.Join(dir, "streamarr.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	rootID, err := db.CreateLibraryRoot("movies", dir, "movies")
	if err != nil {
		t.Fatal(err)
	}
	mediaID, err := db.UpsertMediaFile(&models.MediaFile{
		LibraryRootID:    rootID,
		Path:             path,
		Filename:         filepath.Base(path),
		ScannedAt:        time.Now(),
		NeedsAttention:   true,
		AttentionReasons: "Unknown language audio: stream 1",
	})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := db.CreateJob(mediaID, []models.Operation{{Type: "set_language", StreamIndex: 1, Language: lang}})
	if err != nil {
		t.Fatal(err)
	}

	for _, hook := range before {
		hook(path)
	}
	processJob(jobID)

	job, err := db.GetJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	return path, mediaID, job
}
