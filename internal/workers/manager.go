package workers

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"collaborative/internal/model"
	"collaborative/internal/storage"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

const (
	cleanupInterval    = 1 * time.Hour
	recoveryInterval   = 5 * time.Minute
	stalledTaskTimeout = 30 * time.Minute
	oldFilesAge        = 48 * time.Hour
)

// Manager manages background workers: cleanup and stalled-task recovery.
type Manager struct {
	logger      *zap.SugaredLogger
	taskStorage *storage.TaskStorage
	workDir     string
}

// NewManager creates a new background worker manager.
func NewManager(logger *zap.SugaredLogger, taskStorage *storage.TaskStorage, workDir string) *Manager {
	return &Manager{
		logger:      logger,
		taskStorage: taskStorage,
		workDir:     workDir,
	}
}

// Start launches background goroutines. They run until ctx is cancelled.
func (m *Manager) Start(ctx context.Context) {
	go m.runCleanup(ctx)
	go m.runRecovery(ctx)
}

// runCleanup periodically deletes expired results from the database.
func (m *Manager) runCleanup(ctx context.Context) {
	ticker := time.NewTicker(cleanupInterval)
	defer ticker.Stop()
	m.cleanExpiredResults()

	for {
		select {
		case <-ctx.Done():
			m.logger.Info("Cleanup worker stopped")
			return
		case <-ticker.C:
			m.cleanExpiredResults()
		}
	}
}

// runRecovery periodically marks stalled processing tasks as failed.
func (m *Manager) runRecovery(ctx context.Context) {
	ticker := time.NewTicker(recoveryInterval)
	defer ticker.Stop()

	// Run once immediately on start to recover from crash
	m.recoverStalledTasks()

	for {
		select {
		case <-ctx.Done():
			m.logger.Info("Recovery worker stopped")
			return
		case <-ticker.C:
			m.recoverStalledTasks()
		}
	}
}

func (m *Manager) cleanExpiredResults() {
	if m.taskStorage == nil {
		return
	}
	if err := m.taskStorage.CleanExpiredCalibrations(); err != nil {
		m.logger.Warnf("Calibration cleanup failed: %v", err)
	}
	m.cleanCalibrationFiles()
	if err := m.taskStorage.CleanExpiredResults(); err != nil {
		m.logger.Warnf("Failed to clean expired results: %v", err)
	} else {
		m.logger.Debug("Expired results cleaned")
	}
	if err := m.taskStorage.CleanExpiredTasks(); err != nil {
		m.logger.Warnf("Failed to clean expired tasks: %v", err)
	} else {
		m.logger.Debug("Expired tasks cleaned")
	}
	m.cleanStaleTaskWorkDirs()
}

// cleanStaleTaskWorkDirs removes old per-task scratch directories left behind
// by older runs or process termination. Active tasks and shared tmp directories
// (uploads, product cache, solver files) are never touched.
func (m *Manager) cleanStaleTaskWorkDirs() {
	entries, err := os.ReadDir(m.workDir)
	if err != nil {
		m.logger.Warnf("Failed to scan task work directories: %v", err)
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := uuid.Parse(entry.Name()); err != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil || time.Since(info.ModTime()) < oldFilesAge {
			continue
		}
		task, err := m.taskStorage.GetTaskByID(entry.Name())
		if err != nil {
			m.logger.Warnf("Failed to check stale task directory %s: %v", entry.Name(), err)
			continue
		}
		if task != nil && (task.Status == model.StatusPending || task.Status == model.StatusProcessing) {
			continue
		}
		dir := filepath.Join(m.workDir, entry.Name())
		if err := os.RemoveAll(dir); err != nil {
			m.logger.Warnf("Failed to remove stale task directory %s: %v", dir, err)
		} else {
			m.logger.Infof("Removed stale task work directory: %s", dir)
		}
	}
}

// A crash can bypass the per-session defer. Only marked calibration directories
// are eligible; neither solver assets nor other processing files are touched.
func (m *Manager) cleanCalibrationFiles() {
	entries, err := os.ReadDir(m.workDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(m.workDir, entry.Name())
		marker, err := os.Lstat(filepath.Join(dir, ".calibration"))
		if err != nil || !marker.Mode().IsRegular() || time.Since(marker.ModTime()) < 24*time.Hour {
			continue
		}
		if err = os.RemoveAll(dir); err != nil {
			m.logger.Warn("Calibration temporary file cleanup failed")
		}
	}
}

func (m *Manager) recoverStalledTasks() {
	if m.taskStorage == nil {
		return
	}
	if err := m.taskStorage.FailStalledTasks(stalledTaskTimeout); err != nil {
		m.logger.Warnf("Failed to recover stalled tasks: %v", err)
	}
}
