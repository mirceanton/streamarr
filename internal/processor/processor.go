package processor

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mirceanton/streamarr/internal/db"
	"github.com/mirceanton/streamarr/internal/models"
	"github.com/mirceanton/streamarr/internal/scanner"
)

var (
	processorOnce sync.Once
	jobCh         = make(chan int64, 100)
)

// Start begins the background job processor with the configured number of parallel workers.
// On startup it resets any jobs that were left in "running" state (interrupted by a previous
// shutdown) back to "pending", then re-enqueues all pending jobs.
func Start() {
	processorOnce.Do(func() {
		workers := db.GetParallelJobs()
		if workers < 1 {
			workers = 1
		}
		log.Printf("starting %d job worker(s)", workers)
		for i := 0; i < workers; i++ {
			go processLoop()
		}

		if err := db.ResetRunningJobs(); err != nil {
			log.Printf("reset interrupted jobs: %v", err)
		}

		pending, err := db.GetPendingJobs()
		if err != nil {
			log.Printf("get pending jobs on startup: %v", err)
			return
		}
		if len(pending) > 0 {
			log.Printf("re-enqueuing %d pending job(s) from previous run", len(pending))
			for _, j := range pending {
				Enqueue(j.ID)
			}
		}
	})
}

// Enqueue adds a job ID to the processing queue.
func Enqueue(jobID int64) {
	jobCh <- jobID
}

func processLoop() {
	for jobID := range jobCh {
		processJob(jobID)
	}
}

func processJob(jobID int64) {
	job, err := db.GetJob(jobID)
	if err != nil {
		log.Printf("get job %d: %v", jobID, err)
		return
	}

	if job.Status != "pending" {
		return
	}

	db.UpdateJobStatus(jobID, "running")

	var ops []models.Operation
	if err := json.Unmarshal([]byte(job.Operations), &ops); err != nil {
		failJob(jobID, fmt.Sprintf("parse operations: %v", err))
		return
	}

	mf, err := db.GetMediaFile(job.MediaFileID)
	if err != nil {
		failJob(jobID, fmt.Sprintf("get media file: %v", err))
		return
	}

	// Set language metadata on streams
	var setLangOps []models.Operation
	for _, op := range ops {
		if op.Type == "set_language" {
			setLangOps = append(setLangOps, op)
		}
	}
	if len(setLangOps) > 0 {
		cmd, err := buildSetLanguageCommand(mf.Path, setLangOps)
		if err != nil {
			failJob(jobID, fmt.Sprintf("build set-language command: %v", err))
			return
		}
		db.UpdateJobCommand(jobID, strings.Join(cmd.Args, " "))
		output, err := cmd.CombinedOutput()
		if err != nil {
			failJob(jobID, fmt.Sprintf("ffmpeg set-language failed: %v\nOutput: %s", err, string(output)))
			tmpPath := mf.Path + ".tmp" + filepath.Ext(mf.Path)
			os.Remove(tmpPath)
			return
		}
		tmpPath := mf.Path + ".tmp" + filepath.Ext(mf.Path)
		// ffmpeg exits successfully even when the container drops the tag, so
		// check the output before it replaces the original.
		if err := verifyLanguageTags(tmpPath, setLangOps); err != nil {
			os.Remove(tmpPath)
			failJob(jobID, fmt.Sprintf("set-language: %v; file left unchanged", err))
			return
		}
		if err := os.Rename(tmpPath, mf.Path); err != nil {
			failJob(jobID, fmt.Sprintf("rename temp file after set-language: %v", err))
			return
		}
	}

	// Delete external subtitle files
	for _, op := range ops {
		if op.Type == "delete_external_subtitle" {
			if err := os.Remove(op.SourcePath); err != nil {
				failJob(jobID, fmt.Sprintf("delete external subtitle %s: %v", filepath.Base(op.SourcePath), err))
				return
			}
		}
	}

	// Execute embed operations first — new streams are appended, so original indices stay valid
	currentSubCount := len(mf.SubtitleTracks)
	for _, op := range ops {
		if op.Type == "embed_subtitle" {
			if err := embedSubtitle(mf.Path, op, currentSubCount); err != nil {
				failJob(jobID, fmt.Sprintf("embed subtitle %s: %v", filepath.Base(op.SourcePath), err))
				return
			}
			currentSubCount++
		}
	}

	// Execute extract operations
	for _, op := range ops {
		if op.Type == "extract_subtitle" {
			if err := extractSubtitle(mf.Path, op); err != nil {
				failJob(jobID, fmt.Sprintf("extract subtitle stream %d: %v", op.StreamIndex, err))
				return
			}
		}
	}

	// Collect streams to remove
	var removeIndices []int
	for _, op := range ops {
		if op.Type == "remove_audio" || op.Type == "remove_subtitle" {
			removeIndices = append(removeIndices, op.StreamIndex)
		}
	}

	if len(removeIndices) > 0 {
		cmd, err := buildRemoveCommand(mf.Path, removeIndices)
		if err != nil {
			failJob(jobID, fmt.Sprintf("build ffmpeg command: %v", err))
			return
		}

		db.UpdateJobCommand(jobID, strings.Join(cmd.Args, " "))

		output, err := cmd.CombinedOutput()
		if err != nil {
			failJob(jobID, fmt.Sprintf("ffmpeg failed: %v\nOutput: %s", err, string(output)))
			// Clean up temp file
			tmpPath := mf.Path + ".tmp" + filepath.Ext(mf.Path)
			os.Remove(tmpPath)
			return
		}

		// Atomic rename
		tmpPath := mf.Path + ".tmp" + filepath.Ext(mf.Path)
		if err := os.Rename(tmpPath, mf.Path); err != nil {
			failJob(jobID, fmt.Sprintf("rename temp file: %v", err))
			return
		}
	}

	// Handle audio conversion (music files)
	for _, op := range ops {
		if op.Type == "convert_audio" {
			if err := convertAudio(mf, op, jobID); err != nil {
				failJob(jobID, err.Error())
				return
			}
			db.UpdateJobStatus(jobID, "done")
			return
		}
	}

	// Re-probe and update DB
	audioTracks, subtitleTracks, err := scanner.Probe(mf.Path)
	if err != nil {
		log.Printf("re-probe after job %d: %v", jobID, err)
	} else {
		db.DeleteTracksForFile(mf.ID)
		preferredLangs, _ := db.GetPreferredLanguages()
		// Use per-item override if one is set, matching the scanner's behavior
		effectiveLangs := preferredLangs
		if len(mf.LanguageOverride) > 0 {
			effectiveLangs = mf.LanguageOverride
		}
		effectiveSubtitleFormat, _ := db.GetPreferredSubtitleFormat()
		if mf.SubtitleFormatOverride != "" {
			effectiveSubtitleFormat = mf.SubtitleFormatOverride
		}

		for _, t := range audioTracks {
			t.MediaFileID = mf.ID
			db.InsertAudioTrack(&t)
		}

		for _, t := range subtitleTracks {
			t.MediaFileID = mf.ID
			db.InsertSubtitleTrack(&t)
		}

		// Refresh external subtitle file list before computing attention so external sub formats are checked.
		extSubs, err := scanner.ScanExternalSubtitles(mf)
		if err != nil {
			log.Printf("scan external subtitles after job %d: %v", jobID, err)
		}

		needsAttention, attentionReasons := scanner.ComputeAttentionReasons(audioTracks, subtitleTracks, extSubs, effectiveLangs, effectiveSubtitleFormat)

		// Update file info
		info, _ := os.Stat(mf.Path)
		if info != nil {
			db.DB.Exec(`UPDATE media_files SET size_bytes = ?, scanned_at = ?, needs_attention = (CASE WHEN warnings_suppressed = 1 THEN 0 ELSE ? END), attention_reasons = ? WHERE id = ?`,
				info.Size(), time.Now(), needsAttention, attentionReasons, mf.ID)
		}
	}

	db.UpdateJobStatus(jobID, "done")
}

func extractSubtitle(inputPath string, op models.Operation) error {
	outputPath := op.OutputPath
	if outputPath == "" {
		return fmt.Errorf("no output path specified for extraction")
	}

	cmd := exec.Command("ffmpeg",
		"-y",
		"-i", inputPath,
		"-map", fmt.Sprintf("0:%d", op.StreamIndex),
		"-c", "copy",
		outputPath,
	)

	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, string(output))
	}
	return nil
}

func embedSubtitle(inputPath string, op models.Operation, newSubStreamIdx int) error {
	if op.SourcePath == "" {
		return fmt.Errorf("no source path specified for embed")
	}

	args := []string{
		"-y",
		"-i", inputPath,
		"-i", op.SourcePath,
		"-map", "0",
		"-map", "1:0",
		"-c", "copy",
	}

	if op.Language != "" {
		args = append(args,
			fmt.Sprintf("-metadata:s:s:%d", newSubStreamIdx),
			fmt.Sprintf("language=%s", op.Language),
		)
	}

	if op.Forced || op.SDH {
		var dispositions []string
		if op.Forced {
			dispositions = append(dispositions, "forced")
		}
		if op.SDH {
			dispositions = append(dispositions, "hearing_impaired")
		}
		args = append(args,
			fmt.Sprintf("-disposition:s:s:%d", newSubStreamIdx),
			strings.Join(dispositions, "+"),
		)
	}

	tmpPath := inputPath + ".tmp" + filepath.Ext(inputPath)
	args = append(args, tmpPath)

	cmd := exec.Command("ffmpeg", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("%v: %s", err, string(output))
	}

	if err := os.Rename(tmpPath, inputPath); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("rename temp file: %v", err)
	}

	// Delete the source file after it has been successfully embedded
	if err := os.Remove(op.SourcePath); err != nil {
		log.Printf("warning: remove embedded subtitle source %s: %v", op.SourcePath, err)
	}

	return nil
}

func buildRemoveCommand(inputPath string, removeIndices []int) (*exec.Cmd, error) {
	// Get all stream indices via ffprobe
	audioTracks, subtitleTracks, err := scanner.Probe(inputPath)
	if err != nil {
		return nil, err
	}

	removeSet := make(map[int]bool)
	for _, idx := range removeIndices {
		removeSet[idx] = true
	}

	// Build -map arguments: include all streams EXCEPT the ones being removed
	// We need to discover all stream indices. We'll use -map 0 and then -map -0:idx for removals.
	// Actually, it's cleaner to explicitly map what we want.
	// But we don't know video stream indices from our data. Let's use the negative mapping approach.

	args := []string{
		"-y",
		"-i", inputPath,
		"-map", "0",
	}

	// Add negative mappings for streams to remove
	for _, idx := range removeIndices {
		args = append(args, "-map", fmt.Sprintf("-0:%d", idx))
	}

	args = append(args, "-c", "copy")

	tmpPath := inputPath + ".tmp" + filepath.Ext(inputPath)
	args = append(args, tmpPath)

	// Validate: ensure we're not removing all audio tracks
	remainingAudio := 0
	for _, t := range audioTracks {
		if !removeSet[t.StreamIndex] {
			remainingAudio++
		}
	}
	if remainingAudio == 0 && len(audioTracks) > 0 {
		return nil, fmt.Errorf("cannot remove all audio tracks")
	}

	_ = subtitleTracks // subtitles can all be removed

	cmd := exec.Command("ffmpeg", args...)
	return cmd, nil
}

func buildSetLanguageCommand(inputPath string, ops []models.Operation) (*exec.Cmd, error) {
	args := []string{"-y", "-i", inputPath, "-map", "0", "-c", "copy"}
	for _, op := range ops {
		args = append(args,
			fmt.Sprintf("-metadata:s:%d", op.StreamIndex),
			fmt.Sprintf("language=%s", op.Language),
		)
	}
	tmpPath := inputPath + ".tmp" + filepath.Ext(inputPath)
	args = append(args, tmpPath)
	return exec.Command("ffmpeg", args...), nil
}

// verifyLanguageTags checks that each set_language operation's tag is present in
// the file at path.
func verifyLanguageTags(path string, ops []models.Operation) error {
	audioTracks, subtitleTracks, err := scanner.Probe(path)
	if err != nil {
		return fmt.Errorf("verify language tags: %w", err)
	}

	languages := make(map[int]string)
	for _, t := range audioTracks {
		languages[t.StreamIndex] = t.Language
	}
	for _, t := range subtitleTracks {
		languages[t.StreamIndex] = t.Language
	}

	for _, op := range ops {
		if !strings.EqualFold(languages[op.StreamIndex], op.Language) {
			return fmt.Errorf("the %s container did not keep language %q on stream %d",
				filepath.Ext(path), op.Language, op.StreamIndex)
		}
	}
	return nil
}

// convertAudio executes a convert_audio operation, replacing the source file with the converted output.
// For same-extension conversions (e.g. FLAC→FLAC re-encode): writes to .tmp file then atomically renames.
// For different-extension conversions (e.g. WAV→FLAC): writes to new path then deletes original.
func convertAudio(mf *models.MediaFile, op models.Operation, jobID int64) error {
	targetExt := scanner.AudioFileExtension(op.TargetCodec)
	inputExt := strings.ToLower(strings.TrimPrefix(filepath.Ext(mf.Path), "."))
	baseName := strings.TrimSuffix(mf.Path, filepath.Ext(mf.Path))

	// ffmpeg always writes to a temporary path to enable atomic replacement
	tmpPath := mf.Path + ".tmp." + targetExt

	args := buildConvertAudioArgs(mf.Path, tmpPath, op)
	cmd := exec.Command("ffmpeg", args...)

	db.UpdateJobCommand(jobID, strings.Join(cmd.Args, " "))

	cmdOutput, err := cmd.CombinedOutput()
	if err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("ffmpeg convert failed: %v\nOutput: %s", err, string(cmdOutput))
	}

	// Determine final path and move files
	var finalPath string
	if targetExt == inputExt {
		// Same extension: rename tmp over original
		if err := os.Rename(tmpPath, mf.Path); err != nil {
			os.Remove(tmpPath)
			return fmt.Errorf("rename converted file: %w", err)
		}
		finalPath = mf.Path
	} else {
		// Different extension: move tmp to new path, delete original
		finalPath = baseName + "." + targetExt
		if err := os.Rename(tmpPath, finalPath); err != nil {
			os.Remove(tmpPath)
			return fmt.Errorf("rename converted file: %w", err)
		}
		if err := os.Remove(mf.Path); err != nil {
			log.Printf("warning: remove original after conversion %s: %v", mf.Path, err)
		}
	}

	// Re-probe the converted file
	meta, err := scanner.ProbeMusic(finalPath)
	if err != nil {
		log.Printf("re-probe after conversion job %d: %v", jobID, err)
		meta = &scanner.MusicProbeResult{Codec: op.TargetCodec}
	}

	newFilename := filepath.Base(finalPath)
	newExt := strings.ToLower(strings.TrimPrefix(filepath.Ext(newFilename), "."))

	var newSize int64
	if fi, statErr := os.Stat(finalPath); statErr == nil {
		newSize = fi.Size()
	}

	effectiveAudioFormat, _ := db.GetPreferredAudioFormat()
	albumKey := mf.Artist + "/" + mf.Album
	if override, _ := db.GetAudioFormatOverride(mf.LibraryRootID, albumKey, "album"); override != "" {
		effectiveAudioFormat = override
	}
	minBitrate, _ := db.GetPreferredMinBitrate()
	needsAttention, attentionReasons := scanner.ComputeMusicAttentionReasons(meta.Codec, meta.Bitrate, effectiveAudioFormat, minBitrate)

	db.UpdateMusicFilePath(mf.ID, finalPath, newFilename, newExt, meta.Codec, meta.Bitrate, meta.SampleRate, meta.BitDepth)
	db.DB.Exec(`UPDATE media_files SET size_bytes = ?, scanned_at = ?, needs_attention = (CASE WHEN warnings_suppressed = 1 THEN 0 ELSE ? END), attention_reasons = ? WHERE id = ?`,
		newSize, time.Now(), needsAttention, attentionReasons, mf.ID)

	return nil
}

func buildConvertAudioArgs(inputPath, outputPath string, op models.Operation) []string {
	args := []string{"-y", "-i", inputPath}

	switch strings.ToLower(op.TargetCodec) {
	case "flac":
		args = append(args, "-c:a", "flac", "-compression_level", "8")
	case "mp3":
		bitrate := op.TargetBitrate
		if bitrate <= 0 {
			bitrate = 320
		}
		args = append(args, "-c:a", "libmp3lame", "-b:a", fmt.Sprintf("%dk", bitrate))
	case "aac":
		bitrate := op.TargetBitrate
		if bitrate <= 0 {
			bitrate = 256
		}
		args = append(args, "-c:a", "aac", "-b:a", fmt.Sprintf("%dk", bitrate))
	case "opus":
		bitrate := op.TargetBitrate
		if bitrate <= 0 {
			bitrate = 192
		}
		args = append(args, "-c:a", "libopus", "-b:a", fmt.Sprintf("%dk", bitrate))
	}

	args = append(args, "-map_metadata", "0", outputPath)
	return args
}

func failJob(jobID int64, errMsg string) {
	log.Printf("job %d failed: %s", jobID, errMsg)
	db.UpdateJobError(jobID, errMsg)
	db.UpdateJobStatus(jobID, "failed")
}
