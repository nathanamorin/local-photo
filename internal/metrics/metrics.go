// Package metrics holds the Prometheus collectors local-photo exports on
// its metrics listener.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// Uploads counts finished upload sessions by result
	// (committed, deduplicated, failed).
	Uploads = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "local_photo_uploads_total",
		Help: "Upload sessions that reached a final state, by result.",
	}, []string{"result"})

	// UploadedBytes counts bytes accepted into the cache from clients.
	UploadedBytes = promauto.NewCounter(prometheus.CounterOpts{
		Name: "local_photo_uploaded_bytes_total",
		Help: "Bytes received from clients for upload sessions.",
	})

	// ArchiveOps counts archive operations by op and result.
	ArchiveOps = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "local_photo_archive_operations_total",
		Help: "Archive object store operations, by op (put, stat, get) and result (ok, error, mismatch).",
	}, []string{"op", "result"})

	// IntegrityEvents counts verification failures and repairs by target
	// (cache, archive) and kind.
	IntegrityEvents = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "local_photo_integrity_events_total",
		Help: "Integrity verification failures and repairs, by target and kind.",
	}, []string{"target", "kind"})

	// Blobs is the number of blobs by location and state, refreshed
	// periodically.
	Blobs = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "local_photo_blobs",
		Help: "Blobs by location (cache, archive) and state.",
	}, []string{"location", "state"})

	// BlobBytes is the total size of blobs by location and state.
	BlobBytes = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "local_photo_blob_bytes",
		Help: "Total bytes of blobs by location (cache, archive) and state.",
	}, []string{"location", "state"})

	// PendingUploads is the number of upload sessions by non-final state.
	PendingUploads = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "local_photo_pending_uploads",
		Help: "Upload sessions in a non-final state (receiving, finalizing).",
	}, []string{"state"})

	// Files is the number of live files by catalog.
	Files = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "local_photo_files",
		Help: "Live files by catalog.",
	}, []string{"catalog"})

	// MaintenanceRuns counts background maintenance tasks by task and result.
	MaintenanceRuns = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "local_photo_maintenance_runs_total",
		Help: "Background maintenance task runs, by task and result.",
	}, []string{"task", "result"})

	// LastManifestExport is the Unix time of the last successful manifest
	// export to the archive.
	LastManifestExport = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "local_photo_last_manifest_export_timestamp_seconds",
		Help: "Unix time of the last successful library manifest export to the archive.",
	})
)
