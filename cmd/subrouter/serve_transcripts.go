package main

import (
	"context"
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
	transcriptCopier                 *transcript.Copier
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
		w.transcriptAzureMaxBytesPerSecond = -1 // no cap, where the client takes zero for its default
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
func (w *worker) startTranscriptSync() {
	gcs := strings.TrimSpace(*w.transcriptGCSURI)
	if w.transcriptSegmentMode {
		if gcs != "" || w.transcriptAzureDestination != "" {
			slog.Warn("--transcript-gcs-uri and --transcript-azure-url copy the files of --transcripts, and there are none while transcripts stream to a container")
		}
		return
	}
	var clouds []transcript.Cloud
	retention, maxBytes := *w.transcriptLocalRetention, w.transcriptMaxLocalBytes
	add := func(destination string, cloud transcript.Cloud, err error) {
		if err != nil {
			slog.Error("transcripts are not copied there, and none is deleted here", "destination", destination, "error", err,
				"do", "check the address, and for Azure SUBROUTER_TRANSCRIPT_AZURE_KEY_FILE or SUBROUTER_TRANSCRIPT_AZURE_SAS")
			retention, maxBytes = 0, 0 // another cloud may have a file, and this one still has to get it
			return
		}
		slog.Info("transcripts are copied", "destination", cloud.Destination(), "interval", w.transcriptGCSSyncInterval.String())
		clouds = append(clouds, cloud)
	}
	if gcs != "" {
		bucket, err := transcript.NewGCSBucket(gcs)
		add(gcs, bucket, err)
	}
	if w.transcriptAzureDestination != "" {
		container, err := transcript.NewAzureBlobClient(transcript.AzureBlobClientConfig{
			Destination: w.transcriptAzureDestination, AccountKey: w.transcriptAzureKey,
			SASToken:          os.Getenv("SUBROUTER_TRANSCRIPT_AZURE_SAS"),
			MaxBytesPerSecond: w.transcriptAzureMaxBytesPerSecond,
		})
		add(w.transcriptAzureDestination, container, err)
	}
	w.transcriptCopier = transcript.NewCopier(transcript.CopierConfig{
		Dir: *w.transcriptDir, Clouds: clouds, Interval: *w.transcriptGCSSyncInterval, Timeout: *w.transcriptGCSSyncTimeout,
		Retention: retention, MaxBytes: maxBytes, Logger: slog.Default(),
	})
	go w.transcriptCopier.Run(context.Background())
}

// forgetTranscripts deletes what the clouds hold of a folder of transcripts that is gone here.
func (w *worker) forgetTranscripts(ctx context.Context, folder string) error {
	if w.transcriptSegmentMode {
		slog.Warn("a deleted tenant's transcripts are still in the container, which this daemon can only write to", "folder", folder,
			"do", "delete that folder in the container")
	}
	return w.transcriptCopier.Forget(ctx, folder)
}
