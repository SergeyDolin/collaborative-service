package handlers

import (
	"collaborative/internal/cache"
	"collaborative/internal/middlewares"
	"collaborative/internal/model"
	"collaborative/internal/services"
	"collaborative/internal/storage"
	"collaborative/internal/telemetry"
	"collaborative/internal/validators"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// MeasurementHandler обрабатывает запросы по измерениям
type MeasurementHandler struct {
	dbStorage      *storage.DBStorage
	taskStorage    *storage.TaskStorage
	measurementSvc *services.MeasurementService
	fileSvc        *services.FileService
	cacheSvc       *services.CacheService
	historyCache   *cache.HistoryCache
	logger         *zap.SugaredLogger
}

var measurementProcessingSlots = make(chan struct{}, 1)

// NewMeasurementHandler создает новый обработчик измерений
func NewMeasurementHandler(
	dbStorage *storage.DBStorage,
	taskStorage *storage.TaskStorage,
	logger *zap.SugaredLogger,
) *MeasurementHandler {
	h := &MeasurementHandler{
		dbStorage:    dbStorage,
		taskStorage:  taskStorage,
		historyCache: cache.NewHistoryCache(5*time.Minute, 100),
		logger:       logger,
	}
	h.measurementSvc = h.NewMeasurementService()
	return h
}

// ProcessMeasurementHandler обрабатывает загрузку и обработку измерений
func (h *MeasurementHandler) ProcessMeasurementHandler(w http.ResponseWriter, r *http.Request) {
	login, ok := middlewares.GetUserFromContext(r.Context())
	if !ok {
		SendJSONError(w, "Unauthorized", http.StatusUnauthorized, h.logger)
		return
	}

	// Проверяем размер запроса перед парсингом multipart формы
	if r.ContentLength > 1<<30 { // 1 GB
		SendJSONError(w, "File too large. Maximum size: 1 GB", http.StatusRequestEntityTooLarge, h.logger)
		return
	}

	// Устанавливаем максимальный размер для multipart формы
	if err := r.ParseMultipartForm(1 << 30); err != nil { // 1 GB
		SendJSONError(w, "Failed to parse form: "+err.Error(), http.StatusBadRequest, h.logger)
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}

	// Парсим конфигурацию
	configJSON := r.FormValue("config")
	if configJSON == "" {
		SendJSONError(w, "Config required", http.StatusBadRequest, h.logger)
		return
	}

	var config model.UserProcessingConfig
	if err := json.Unmarshal([]byte(configJSON), &config); err != nil {
		SendJSONError(w, "Invalid config", http.StatusBadRequest, h.logger)
		return
	}

	// Валидируем конфигурацию
	configValidator := validators.NewConfigValidator()
	if err := configValidator.ValidateProcessingConfig(&config); err != nil {
		SendJSONError(w, err.Error(), http.StatusBadRequest, h.logger)
		return
	}

	// Получаем загруженный файл
	file, header, err := r.FormFile("file")
	if err != nil {
		SendJSONError(w, "File upload failed", http.StatusBadRequest, h.logger)
		return
	}
	defer file.Close()

	// Валидируем файл
	fileValidator := validators.NewFileValidator()
	if err := fileValidator.ValidateFilename(header.Filename); err != nil {
		SendJSONError(w, err.Error(), http.StatusBadRequest, h.logger)
		return
	}

	if err := fileValidator.ValidateFileSize(header.Size); err != nil {
		SendJSONError(w, err.Error(), http.StatusBadRequest, h.logger)
		return
	}

	// Читаем данные файла
	fileData, err := io.ReadAll(file)
	if err != nil {
		SendJSONError(w, "Failed to read file", http.StatusInternalServerError, h.logger)
		return
	}

	if services.IsMeasurementArchive(header.Filename) {
		taskIDs, err := h.createArchiveMeasurementTasks(login, config, header.Filename, fileData)
		if err != nil {
			h.logger.Errorf("Failed to create archive tasks: %v", err)
			SendJSONError(w, err.Error(), http.StatusBadRequest, h.logger)
			return
		}
		h.historyCache.Invalidate(login)
		h.logger.Infof("Archive tasks created: %d for user: %s", len(taskIDs), login)
		SendJSONResponse(w, http.StatusAccepted, map[string]interface{}{
			"taskId":   taskIDs[0],
			"taskIds":  taskIDs,
			"count":    len(taskIDs),
			"message":  "Batch processing started",
			"filename": header.Filename,
		}, h.logger)
		return
	}

	taskID, err := h.createMeasurementTask(login, config, header.Filename, fileData)
	if err != nil {
		h.logger.Errorf("Failed to create task: %v", err)
		SendJSONError(w, "Failed to create task", http.StatusInternalServerError, h.logger)
		return
	}

	// Инвалидируем кэш
	h.historyCache.Invalidate(login)

	h.logger.Infof("Task created: %s for user: %s", taskID, login)

	SendJSONResponse(w, http.StatusAccepted, map[string]interface{}{
		"taskId":  taskID,
		"message": "Processing started",
	}, h.logger)
}

func (h *MeasurementHandler) createMeasurementTask(login string, config model.UserProcessingConfig, filename string, fileData []byte) (string, error) {
	taskID := uuid.New().String()
	task := &model.ProcessingTask{
		ID:        taskID,
		UserLogin: login,
		Config:    config,
		Filename:  filepath.Base(filename),
		Status:    model.StatusPending,
		CreatedAt: time.Now(),
	}

	if err := h.taskStorage.CreateTask(task); err != nil {
		return "", err
	}

	uploadPath, err := h.persistUpload(taskID, filename, fileData)
	if err != nil {
		h.logger.Errorf("Failed to persist upload for task %s: %v", taskID, err)
		h.taskStorage.UpdateTask(&model.ProcessingTask{
			ID:           taskID,
			Status:       model.StatusFailed,
			ErrorMessage: "Failed to persist uploaded file",
		})
		return "", err
	}

	// Запускаем обработку асинхронно
	go h.processTaskAsync(taskID, login, config, uploadPath, filepath.Base(filename), int64(len(fileData)))
	return taskID, nil
}

func (h *MeasurementHandler) createArchiveMeasurementTasks(login string, config model.UserProcessingConfig, filename string, archiveData []byte) ([]string, error) {
	batchID := uuid.NewString()
	batchDir := filepath.Join("./tmp", "archive_uploads", batchID)
	defer os.RemoveAll(batchDir)

	archivePath := filepath.Join(batchDir, filepath.Base(filename))
	if err := os.MkdirAll(batchDir, 0755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(archivePath, archiveData, 0600); err != nil {
		return nil, err
	}

	extractDir := filepath.Join(batchDir, "extracted")
	if err := services.ExtractMeasurementArchive(archivePath, filename, extractDir); err != nil {
		return nil, err
	}
	obsPaths, err := services.FindObservationFiles(extractDir)
	if err != nil {
		return nil, err
	}

	taskIDs := make([]string, 0, len(obsPaths))
	for _, obsPath := range obsPaths {
		obsData, err := os.ReadFile(obsPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read archive entry %s: %w", filepath.Base(obsPath), err)
		}
		taskID, err := h.createMeasurementTask(login, config, filepath.Base(obsPath), obsData)
		if err != nil {
			return nil, err
		}
		taskIDs = append(taskIDs, taskID)
	}
	return taskIDs, nil
}

// GetHistoryHandler возвращает историю обработок с кэшированием
func (h *MeasurementHandler) GetHistoryHandler(w http.ResponseWriter, r *http.Request) {
	login, ok := middlewares.GetUserFromContext(r.Context())
	if !ok {
		SendJSONError(w, "Unauthorized", http.StatusUnauthorized, h.logger)
		return
	}

	if h.taskStorage == nil {
		SendJSONError(w, "Storage not initialized", http.StatusInternalServerError, h.logger)
		return
	}

	// Парсим параметры пагинации
	limit := 50
	offset := 0

	if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
		if val, err := strconv.Atoi(limitStr); err == nil {
			limit = val
		}
	}
	if offsetStr := r.URL.Query().Get("offset"); offsetStr != "" {
		if val, err := strconv.Atoi(offsetStr); err == nil {
			offset = val
		}
	}

	// Валидируем параметры
	paginationValidator := validators.NewPaginationValidator(100, 1000000)
	limit, offset, _ = paginationValidator.ValidateLimitOffset(limit, offset)

	filter := storage.TaskFilter{Query: r.URL.Query().Get("q"), Status: r.URL.Query().Get("status"), Method: r.URL.Query().Get("method"), From: r.URL.Query().Get("from"), To: r.URL.Query().Get("to")}
	for _, date := range []string{filter.From, filter.To} {
		if date != "" {
			if _, err := time.Parse("2006-01-02", date); err != nil {
				SendJSONError(w, "Неверная дата фильтра", http.StatusBadRequest, h.logger)
				return
			}
		}
	}
	if len(filter.Query) > 255 || (filter.From != "" && filter.To != "" && filter.From > filter.To) {
		SendJSONError(w, "Проверьте фильтры", http.StatusBadRequest, h.logger)
		return
	}
	// Include all filters; cached entries obey the existing retention rules.
	cacheKey := fmt.Sprintf("%s:%d:%d:%s", login, limit, offset, r.URL.Query().Encode())
	if cachedData, found := h.historyCache.Get(cacheKey); found {
		h.logger.Debugf("Cache hit for user: %s", login)
		SendJSONResponse(w, http.StatusOK, cachedData, h.logger)
		return
	}

	h.logger.Debugf("Cache miss for user: %s, loading from database", login)

	// Загружаем из БД
	tasks, err := h.taskStorage.GetUserTasksWithResults(login, limit, offset, filter)
	if err != nil {
		h.logger.Errorf("Failed to get history: %v", err)
		SendJSONError(w, "История временно недоступна. Попробуйте ещё раз.", http.StatusServiceUnavailable, h.logger)
		return
	}

	if tasks == nil {
		tasks = []map[string]interface{}{}
	}

	// Сохраняем в кэш
	h.historyCache.Set(cacheKey, tasks)

	SendJSONResponse(w, http.StatusOK, tasks, h.logger)
}

// GetTaskStatusHandler возвращает статус задачи
func (h *MeasurementHandler) GetTaskStatusHandler(w http.ResponseWriter, r *http.Request) {
	taskID := r.URL.Query().Get("id")
	if taskID == "" {
		SendJSONError(w, "Task ID required", http.StatusBadRequest, h.logger)
		return
	}

	task, err := h.taskStorage.GetTaskByID(taskID)
	if err != nil {
		h.logger.Errorf("Failed to get task: %v", err)
		SendJSONError(w, "Failed to get task", http.StatusInternalServerError, h.logger)
		return
	}

	if task == nil {
		SendJSONError(w, "Task not found", http.StatusNotFound, h.logger)
		return
	}

	login, ok := GetUserFromContext(r)
	if !ok {
		SendJSONError(w, "Unauthorized", http.StatusUnauthorized, h.logger)
		return
	}
	if task.UserLogin != login {
		SendJSONError(w, "Task not found", http.StatusNotFound, h.logger)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	response := map[string]interface{}{
		"taskId":        task.ID,
		"status":        task.Status,
		"errorMessage":  task.ErrorMessage,
		"createdAt":     task.CreatedAt,
		"processingSec": task.ProcessingSec,
	}

	if stage, ok := telemetry.Default.Stage(task.ID); ok {
		response["stage"] = stage.Name
		response["stageUpdatedAt"] = stage.UpdatedAt
		response["startedAt"] = stage.StartedAt
		response["processingSec"] = time.Since(stage.StartedAt).Seconds()
	}
	response["checkedAt"] = time.Now()
	if task.CompletedAt != nil {
		response["completedAt"] = task.CompletedAt
	}

	// Если задача завершена, загружаем результат
	if task.Status == model.StatusCompleted {
		result, err := h.taskStorage.GetResultByTaskID(taskID)
		if err == nil && result != nil {
			response["result"] = result
		}
	}

	SendJSONResponse(w, http.StatusOK, response, h.logger)
}

// DownloadResultHandler скачивает результат обработки
func (h *MeasurementHandler) DownloadResultHandler(w http.ResponseWriter, r *http.Request) {
	taskID := r.URL.Query().Get("id")
	if taskID == "" {
		SendJSONError(w, "Task ID required", http.StatusBadRequest, h.logger)
		return
	}

	login, ok := middlewares.GetUserFromContext(r.Context())
	if !ok {
		SendJSONError(w, "Unauthorized", http.StatusUnauthorized, h.logger)
		return
	}

	task, err := h.taskStorage.GetTaskByID(taskID)
	if err != nil {
		SendJSONError(w, "Failed to get task", http.StatusInternalServerError, h.logger)
		return
	}
	if task == nil {
		SendJSONError(w, "Task not found", http.StatusNotFound, h.logger)
		return
	}
	if task.UserLogin != login {
		h.logger.Warnf("Access denied: task %s belongs to %s, requested by %s", taskID, task.UserLogin, login)
		SendJSONError(w, "Access denied", http.StatusForbidden, h.logger)
		return
	}

	result, err := h.taskStorage.GetResultByTaskID(taskID)
	if err != nil || result == nil {
		SendJSONError(w, "Result not found", http.StatusNotFound, h.logger)
		return
	}
	if len(result.FullResultFile) == 0 {
		SendJSONError(w, "Result file not available", http.StatusNotFound, h.logger)
		return
	}

	// Формируем информативное имя файла: метод_режим_дата.pos
	method := string(task.Config.Method)
	mode := string(task.Config.Mode)
	dateStr := task.CreatedAt.UTC().Format("2006-01-02")
	downloadName := fmt.Sprintf("solution_%s_%s_%s.pos", method, mode, dateStr)

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s", downloadName))
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(result.FullResultFile)))
	h.logger.Infof("Downloaded result for task %s (user: %s, file: %s, size: %d bytes)", taskID, login, downloadName, len(result.FullResultFile))
	w.Write(result.FullResultFile)

	// Удаляем бинарный blob после выдачи — хранить его дальше нет смысла
	if err := h.taskStorage.ClearResultFile(taskID); err != nil {
		h.logger.Warnf("Failed to clear result file for task %s: %v", taskID, err)
	}
	h.historyCache.Invalidate(login)
}

// GetSystemStatsHandler возвращает системную статистику
func (h *MeasurementHandler) GetSystemStatsHandler(w http.ResponseWriter, r *http.Request) {
	if h.taskStorage == nil {
		SendJSONError(w, "Statistics unavailable", http.StatusServiceUnavailable, h.logger)
		return
	}

	stats, err := h.taskStorage.GetSystemStats()
	if err != nil {
		h.logger.Errorf("Failed to get system stats: %v", err)
		SendJSONError(w, "Statistics unavailable", http.StatusServiceUnavailable, h.logger)
		return
	}

	if h.dbStorage != nil {
		n, err := h.dbStorage.CountOnlineSessions()
		if err != nil {
			h.logger.Errorf("Failed to count online sessions: %v", err)
			SendJSONError(w, "Statistics unavailable", http.StatusServiceUnavailable, h.logger)
			return
		}
		stats["onlineParticipants"] = n
	}

	SendJSONResponse(w, http.StatusOK, stats, h.logger)
}

// processTaskAsync processes a task in the background using MeasurementService.
// All heavy-lifting (file I/O, conversion, download, RTK) is delegated to the service.
func (h *MeasurementHandler) processTaskAsync(taskID, login string, config model.UserProcessingConfig, uploadPath, filename string, size int64) {
	h.logger.Infof("Starting async processing for task: %s (file: %s, size: %.2f MB)",
		taskID, filename, float64(size)/(1024*1024))

	measurementProcessingSlots <- struct{}{}
	defer func() { <-measurementProcessingSlots }()

	fileData, err := os.ReadFile(uploadPath)
	if err != nil {
		h.logger.Errorf("Task %s failed to read persisted upload: %v", taskID, err)
		h.taskStorage.UpdateTask(&model.ProcessingTask{
			ID:           taskID,
			Status:       model.StatusFailed,
			ErrorMessage: "Failed to read uploaded file",
		})
		h.cleanupPersistedUpload(taskID)
		h.historyCache.Invalidate(login)
		return
	}

	ctx := context.Background()
	if err := h.measurementSvc.ProcessMeasurement(ctx, taskID, login, &config, fileData, filename); err != nil {
		h.logger.Errorf("Task %s failed: %v", taskID, err)
	} else {
		h.logger.Infof("Task %s completed successfully", taskID)
	}
	h.cleanupPersistedUpload(taskID)

	// Invalidate cache so next history request reflects updated status
	h.historyCache.Invalidate(login)
}

// NewMeasurementService создаёт MeasurementService с путями по умолчанию.
// Используется хэндлером калибровки.
func (h *MeasurementHandler) NewMeasurementService() *services.MeasurementService {
	const (
		defaultWorkDir   = "./tmp"
		defaultConfigDir = "./cmd/solver/configs"
		defaultSolverDir = "./cmd/solver/app"
		defaultBLQScript = "./cmd/solver/src/generate_blq.py"
		defaultBLQConfig = "./cmd/solver/src/fes_ocean_loading.yml"
	)
	configGen := services.NewConfigGenerator(defaultConfigDir, defaultWorkDir, h.logger)
	downloader := services.NewFileDownloader(defaultWorkDir, h.logger)
	converter := services.NewConverterService(defaultSolverDir, h.logger)
	rtk := services.NewRTKService(defaultSolverDir, defaultWorkDir, h.logger)
	fileSvc := services.NewFileService(defaultWorkDir, h.logger)
	blqSvc := services.NewBLQService(defaultBLQScript, defaultBLQConfig, defaultWorkDir, h.logger)
	return services.NewMeasurementService(
		h.taskStorage, configGen, downloader, converter, rtk, fileSvc, blqSvc,
		defaultWorkDir, h.logger,
	)
}

// MeasurementService возвращает сервис обработки, используемый этим хэндлером.
func (h *MeasurementHandler) MeasurementService() *services.MeasurementService {
	return h.measurementSvc
}

func (h *MeasurementHandler) persistUpload(taskID, filename string, fileData []byte) (string, error) {
	dir := filepath.Join("./tmp", "uploads", taskID)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	uploadPath := filepath.Join(dir, filepath.Base(filename))
	return uploadPath, os.WriteFile(uploadPath, fileData, 0600)
}

func (h *MeasurementHandler) cleanupPersistedUpload(taskID string) {
	dir := filepath.Join("./tmp", "uploads", taskID)
	if err := os.RemoveAll(dir); err != nil {
		h.logger.Warnf("Failed to clean upload dir for task %s: %v", taskID, err)
	}
}
