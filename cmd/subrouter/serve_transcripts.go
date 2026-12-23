package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/discordwell/subrouter/internal/transcript"
)

// serveTranscripts is where transcripts go.
type serveTranscripts struct {
	transcriptAzureDestination       string
	transcriptMaxLocalBytes          int64
	transcriptAzureKey               string
	transcriptAzureMaxBytesPerSecond int64
	transcriptRecorder               *transcript.Recorder
	transcriptSegmentMode            bool
}

// readTranscriptSettings refuses a copy of transcripts to a cloud when no local folder is set.
func (w *worker) readTranscriptSettings() (err error) {
	if strings.TrimSpace(*w.transcriptGCSURI) != "" && strings.TrimSpace(*w.transcriptDir) == "" {
		return errors.New("--transcripts is required when --transcript-gcs-uri is set")
	}
	w.transcriptAzureDestination = strings.TrimSpace(*w.transcriptAzureURL)
	if w.transcriptAzureDestination == "" {
		w.transcriptAzureDestination = strings.TrimSpace(os.Getenv("SUBROUTER_TRANSCRIPT_AZURE_URL"))
	}
	if w.transcriptAzureDestination != "" && strings.TrimSpace(*w.transcriptDir) == "" {
		return errors.New("--transcripts is required when the Azure transcript destination is set")
	}
	w.transcriptMaxLocalBytes, err = parseByteSize(*w.transcriptMaxLocalBytesRaw)
	if err != nil {
		return fmt.Errorf("transcript-max-local-bytes: %w", err)
	}
	return nil
}

// openTranscripts opens the recorder.
func (w *worker) openTranscripts() (err error) {
	w.transcriptAzureKey, err = secretFromEnvironment("SUBROUTER_TRANSCRIPT_AZURE_KEY", "SUBROUTER_TRANSCRIPT_AZURE_KEY_FILE")
	if err != nil {
		return fmt.Errorf("transcript azure key: %w", err)
	}
	w.transcriptAzureMaxBytesPerSecond, err = parseByteSize(*w.transcriptAzureRate)
	if err != nil {
		return fmt.Errorf("transcript-azure-max-bytes-per-second: %w", err)
	}
	if w.transcriptAzureMaxBytesPerSecond == 0 {
		// The syncer reads zero as "use the default", so an explicit 0 from the
		// operator has to say "no cap" in the syncer's own terms.
		w.transcriptAzureMaxBytesPerSecond = -1
	}
	w.transcriptRecorder, w.transcriptSegmentMode, err = newServeTranscriptRecorder(serveTranscriptOptions{
		dir: *w.transcriptDir, storeURL: *w.transcriptStoreURL, host: *w.transcriptHost,
		maxSegmentAge: *w.transcriptSegmentAge, idleSeal: *w.transcriptSegmentIdle, indexFlush: *w.transcriptIndexFlush,
		whois: w.tokenUsageWhoIs,
	})
	if err != nil {
		return err
	}
	return nil
}

// startTranscriptSync starts the copy of whole files to a cloud. Segments are uploaded by the recorder itself.
func (w *worker) startTranscriptSync() error {
	if !w.transcriptSegmentMode {
		if err := startLegacyTranscriptSync(legacyTranscriptSyncOptions{
			dir: *w.transcriptDir, gcsURI: *w.transcriptGCSURI, interval: *w.transcriptGCSSyncInterval, timeout: *w.transcriptGCSSyncTimeout,
			retention: *w.transcriptLocalRetention, maxLocalBytes: w.transcriptMaxLocalBytes, azureDestination: w.transcriptAzureDestination,
			azureKey: w.transcriptAzureKey, azureRate: w.transcriptAzureMaxBytesPerSecond,
		}); err != nil {
			return err
		}
	} else if strings.TrimSpace(*w.transcriptGCSURI) != "" {
		slog.Warn("--transcript-gcs-uri only applies to --transcript-format jsonl; segments upload to Azure")
	}
	return nil
}
