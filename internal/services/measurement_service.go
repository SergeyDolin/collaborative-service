package services

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"collaborative/internal/model"
	"collaborative/internal/parsers"
	"collaborative/internal/storage"
	"collaborative/internal/telemetry"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// MeasurementService содержит бизнес-логику обработки измерений
type MeasurementService struct {
	taskStorage *storage.TaskStorage
	configGen   *ConfigGenerator
	downloader  *FileDownloader
	converter   *ConverterService
	rtk         *RTKService
	fileService *FileService
	blq         *BLQService
	rinexParser *parsers.RINEXParser
	workDir     string
	logger      *zap.SugaredLogger
}

const maxArchiveExtractedBytes = 2 << 30 // 2 GB after decompression

// NewMeasurementService создает новый сервис
func NewMeasurementService(
	taskStorage *storage.TaskStorage,
	configGen *ConfigGenerator,
	downloader *FileDownloader,
	converter *ConverterService,
	rtk *RTKService,
	fileService *FileService,
	blq *BLQService,
	workDir string,
	logger *zap.SugaredLogger,
) *MeasurementService {
	return &MeasurementService{
		taskStorage: taskStorage,
		configGen:   configGen,
		downloader:  downloader,
		converter:   converter,
		rtk:         rtk,
		fileService: fileService,
		blq:         blq,
		rinexParser: parsers.NewRINEXParser(),
		workDir:     workDir,
		logger:      logger,
	}
}

// ProcessMeasurement обрабатывает измерения
func (s *MeasurementService) ProcessMeasurement(
	ctx context.Context,
	taskID string,
	login string,
	config *model.UserProcessingConfig,
	fileData []byte,
	filename string,
) error {
	telemetry.Default.SetStage(taskID, "checking")
	defer telemetry.Default.Forget(taskID)

	s.logger.Infof("Processing measurement: task=%s, method=%s, mode=%s, size=%.2f MB",
		taskID, config.Method, config.Mode, float64(len(fileData))/(1024*1024))

	now := time.Now()
	task := &model.ProcessingTask{
		ID:        taskID,
		UserLogin: login,
		Status:    model.StatusProcessing,
		StartedAt: &now,
	}
	if err := s.taskStorage.UpdateTask(task); err != nil {
		return fmt.Errorf("failed to update task status: %w", err)
	}

	workDir := filepath.Join(s.workDir, taskID)
	if err := os.MkdirAll(workDir, 0755); err != nil {
		s.handleError(taskID, login, fmt.Sprintf("Failed to create work directory: %v", err))
		return err
	}
	// Task work files are scratch data. Clean them on every return path,
	// including solver errors and panics, rather than only after success.
	defer func() {
		if err := os.RemoveAll(workDir); err != nil {
			s.logger.Warnf("Failed to remove work directory %s: %v", workDir, err)
		}
	}()

	obsPath := filepath.Join(workDir, filepath.Base(filename))

	f, err := os.Create(obsPath)
	if err != nil {
		s.handleError(taskID, login, fmt.Sprintf("Failed to create file: %v", err))
		return err
	}
	defer f.Close()

	buffer := make([]byte, 1024*1024)
	offset := 0
	for offset < len(fileData) {
		n := copy(buffer, fileData[offset:])
		if _, err := f.Write(buffer[:n]); err != nil {
			s.handleError(taskID, login, fmt.Sprintf("Failed to write file: %v", err))
			return err
		}
		offset += n
	}

	s.logger.Infof("File saved: %s (size: %.2f MB)", obsPath, float64(len(fileData))/(1024*1024))

	obsPath, err = s.prepareObservationInput(obsPath, filename, workDir)
	if err != nil {
		s.handleError(taskID, login, fmt.Sprintf("Archive preparation failed: %v", err))
		return err
	}

	telemetry.Default.SetStage(taskID, "converting")
	// Конвертируем если нужно
	convertedPath, err := s.converter.ConvertFile(obsPath, workDir)
	if err != nil {
		s.handleError(taskID, login, fmt.Sprintf("File conversion failed: %v", err))
		return err
	}
	rinexPath := convertedPath

	// Антенну читаем из оригинального файла (obsPath), потому что convbin
	// при конвертации RINEX3→RINEX2 может изменить заголовок.
	// GenerateConfig принимает obsPath как antennaSourcePath (variadic аргумент).
	s.logger.Infof("Converted to: %s (antenna source: %s)", rinexPath, obsPath)

	date, err := s.rinexParser.ParseObservationDate(rinexPath)
	if err != nil {
		s.logger.Warnf("Failed to parse RINEX date: %v, using current time", err)
		date = time.Now()
	}

	if err := s.taskStorage.UpdateTaskObservationDate(taskID, date); err != nil {
		s.logger.Warnf("Failed to save observation date: %v", err)
	} else {
		s.logger.Infof("Saved observation date for task %s: %s", taskID, date.Format("2006-01-02"))
	}

	telemetry.Default.SetStage(taskID, "products")
	files := &ProcessingFiles{}
	files.NavigationFile, err = s.downloader.DownloadBroadcastEphemeris(date, taskID)
	if err != nil || files.NavigationFile == "" {
		if err == nil {
			err = fmt.Errorf("empty navigation file path")
		}
		procErr := fmt.Errorf("BRDC unavailable for %s: %w", date.Format("2006-01-02"), err)
		s.handleError(taskID, login, procErr.Error())
		return procErr
	}

	s.generateBLQIfAvailable(rinexPath, taskID, files)

	var outputPath string
	var procErr error

	switch config.Method {
	case model.MethodPPP:
		s.logger.Infof("Using PPP method for task: %s", taskID)

		// PPP-AR products must share one analysis center and product series.
		// Fetch the complete CNES/CLS GRG final set instead of independently selecting
		// the first available SP3, CLK and BIA (which can mix final/rapid series).
		productSet, productErr := s.downloader.DownloadCNESPPPProducts(date, taskID, true)
		if productErr != nil {
			msg := fmt.Sprintf("PRODUCTS_UNAVAILABLE: Для PPP-AR нет полного согласованного комплекта CNES/CLS GRG FIN SP3/CLK/BIA/ATT за %s: %v", date.Format("2006-01-02"), productErr)
			s.handleError(taskID, login, msg)
			return productErr
		}
		files.EphemerisFile = productSet.EphemerisFile
		files.ClockFile = productSet.ClockFile
		files.ERPFile = productSet.ERPFile
		files.BIAFile = productSet.BIAFile
		// Keep the service on RTKLIB's nominal yaw model until the new
		// ORBEX attitude path has been validated on production observations.
		files.AttitudeFile = ""
		files.DCBFile, _ = s.downloader.DownloadDCB(date, taskID)

		// Для PPP нужны точные эфемериды И точные часы. Если один из этих
		// продуктов ещё не опубликован (Final ~2 недели, Rapid ~17ч, Ultra
		// ~3ч после выпуска), обработку запускать бессмысленно — сообщаем
		// пользователю подождать до появления данных за эту дату.
		if files.EphemerisFile == "" || files.ClockFile == "" {
			// Префикс PRODUCTS_UNAVAILABLE: фронт распознаёт такие задачи и
			// показывает сообщение отдельным баннером, а саму задачу удаляет
			// (чтобы не оставалась в истории как ошибочная).
			msg := fmt.Sprintf(
				"PRODUCTS_UNAVAILABLE: Точные эфемериды/часы за %s ещё не "+
					"опубликованы центрами IGS. Для PPP-обработки данных "+
					"«день в день» нужно дождаться выхода Ultra-Rapid "+
					"продукта (обычно в течение суток после наблюдений). "+
					"Попробуйте запустить обработку повторно позже — как "+
					"правило, на следующий день данные уже доступны.",
				date.Format("2006-01-02"))
			s.handleError(taskID, login, msg)
			return fmt.Errorf("precise products not yet available for %s", date.Format("2006-01-02"))
		}

		// ← obsPath передаётся как источник для чтения антенны
		telemetry.Default.SetStage(taskID, "configuring")
		configPath, cfgErr := s.configGen.GenerateConfig(*config, taskID, date, files, rinexPath, obsPath)
		if cfgErr != nil {
			s.handleError(taskID, login, fmt.Sprintf("Config generation failed: %v", cfgErr))
			return cfgErr
		}

		telemetry.Default.SetStage(taskID, "calculating")
		outputPath, procErr = s.rtk.ProcessPPP(
			rinexPath, files.NavigationFile,
			files.EphemerisFile, files.ClockFile,
			configPath, taskID, config.DeviceType)

	case model.MethodRelative:
		s.logger.Infof("Using Relative method for task: %s", taskID)

		// ← obsPath передаётся как источник для чтения антенны
		telemetry.Default.SetStage(taskID, "configuring")
		configPath, cfgErr := s.configGen.GenerateConfig(*config, taskID, date, files, rinexPath, obsPath)
		if cfgErr != nil {
			s.handleError(taskID, login, fmt.Sprintf("Config generation failed: %v", cfgErr))
			return cfgErr
		}

		telemetry.Default.SetStage(taskID, "calculating")
		outputPath, procErr = s.rtk.ProcessRelative(
			rinexPath, "", files.NavigationFile, configPath, taskID, config.DeviceType,
		)

	default: // MethodSingle
		s.logger.Infof("Using Single Point Positioning for task: %s", taskID)

		// ← obsPath передаётся как источник для чтения антенны
		telemetry.Default.SetStage(taskID, "configuring")
		configPath, cfgErr := s.configGen.GenerateConfig(*config, taskID, date, files, rinexPath, obsPath)
		if cfgErr != nil {
			s.handleError(taskID, login, fmt.Sprintf("Config generation failed: %v", cfgErr))
			return cfgErr
		}

		telemetry.Default.SetStage(taskID, "calculating")
		outputPath, procErr = s.rtk.ProcessAbsolute(
			rinexPath, files.NavigationFile, configPath, taskID, config.DeviceType,
		)
	}

	if procErr != nil {
		s.handleError(taskID, login, fmt.Sprintf("Processing failed: %v", procErr))
		return procErr
	}

	telemetry.Default.SetStage(taskID, "saving")
	outputData, err := os.ReadFile(outputPath)
	if err != nil {
		procErr := fmt.Errorf("failed to read solver output: %w", err)
		s.handleError(taskID, login, procErr.Error())
		return procErr
	}
	if len(bytes.TrimSpace(outputData)) == 0 {
		procErr := fmt.Errorf("solver produced an empty output file")
		s.handleError(taskID, login, procErr.Error())
		return procErr
	}

	result := s.parseResult(outputData, taskID, login, config)
	result.RawOutput += satelliteReport(rinexPath, files.EphemerisFile, files.NavigationFile, outputData, config.Mode == model.ModeStatic)
	// Статика хранится дольше (результат фиксированной точки, не траектория).
	// Кинематика — траектория движения, минимальный TTL.
	switch config.Mode {
	case model.ModeStatic:
		result.ExpiresAt = time.Now().Add(7 * 24 * time.Hour)
	case model.ModeKinematic:
		result.ExpiresAt = time.Now().Add(1 * time.Hour)
	default:
		result.ExpiresAt = time.Now().Add(24 * time.Hour)
	}

	if err := s.taskStorage.SaveResult(result); err != nil {
		s.handleError(taskID, login, fmt.Sprintf("Failed to save result: %v", err))
		return err
	}

	completedAt := time.Now()
	task = &model.ProcessingTask{
		ID:            taskID,
		Status:        model.StatusCompleted,
		CompletedAt:   &completedAt,
		ProcessingSec: completedAt.Sub(now).Seconds(),
	}
	if err := s.taskStorage.UpdateTask(task); err != nil {
		return fmt.Errorf("complete task: %w", err)
	}

	s.logger.Infof("Task completed: %s in %.2fs", taskID, task.ProcessingSec)
	return nil
}

func (s *MeasurementService) prepareObservationInput(uploadPath, originalName, workDir string) (string, error) {
	if !IsMeasurementArchive(originalName) {
		return uploadPath, nil
	}

	extractDir := filepath.Join(workDir, "archive")
	if err := ExtractMeasurementArchive(uploadPath, originalName, extractDir); err != nil {
		return "", err
	}

	obsPaths, err := FindObservationFiles(extractDir)
	if err != nil {
		return "", err
	}
	obsPath := obsPaths[0]
	s.logger.Infof("Archive %s unpacked, selected observation file: %s", originalName, obsPath)
	return obsPath, nil
}

func IsMeasurementArchive(filename string) bool {
	lower := strings.ToLower(filename)
	return strings.HasSuffix(lower, ".zip") ||
		strings.HasSuffix(lower, ".tar") ||
		strings.HasSuffix(lower, ".tar.gz") ||
		strings.HasSuffix(lower, ".tgz")
}

func ExtractMeasurementArchive(src, originalName, dst string) error {
	if err := os.MkdirAll(dst, 0755); err != nil {
		return err
	}

	switch {
	case strings.HasSuffix(strings.ToLower(originalName), ".zip"):
		return extractZip(src, dst)
	case strings.HasSuffix(strings.ToLower(originalName), ".tar"):
		return extractTarFile(src, dst)
	case strings.HasSuffix(strings.ToLower(originalName), ".tar.gz"), strings.HasSuffix(strings.ToLower(originalName), ".tgz"):
		return extractTarGzip(src, dst)
	default:
		return fmt.Errorf("unsupported archive format: %s", originalName)
	}
}

func extractZip(src, dst string) error {
	r, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer r.Close()

	remaining := int64(maxArchiveExtractedBytes)
	for _, f := range r.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if int64(f.UncompressedSize64) > remaining {
			return fmt.Errorf("archive is too large after unpacking")
		}
		in, err := f.Open()
		if err != nil {
			return err
		}
		err = writeArchiveFile(dst, f.Name, in, &remaining)
		in.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func extractTarFile(src, dst string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	return extractTar(f, dst)
}

func extractTarGzip(src, dst string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	return extractTar(gz, dst)
}

func extractTar(src io.Reader, dst string) error {
	tr := tar.NewReader(src)
	remaining := int64(maxArchiveExtractedBytes)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		if err := writeArchiveFile(dst, header.Name, tr, &remaining); err != nil {
			return err
		}
	}
}

func writeArchiveFile(root, name string, src io.Reader, remaining *int64) error {
	clean := filepath.Clean(name)
	if filepath.IsAbs(clean) || clean == "." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) || clean == ".." {
		return fmt.Errorf("unsafe path in archive: %s", name)
	}

	target := filepath.Join(root, clean)
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	if targetAbs != rootAbs && !strings.HasPrefix(targetAbs, rootAbs+string(os.PathSeparator)) {
		return fmt.Errorf("unsafe path in archive: %s", name)
	}

	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return err
	}
	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer out.Close()

	n, err := io.Copy(out, io.LimitReader(src, *remaining+1))
	if err != nil {
		return err
	}
	if n > *remaining {
		return fmt.Errorf("archive is too large after unpacking")
	}
	*remaining -= n
	return nil
}

func FindObservationFiles(root string) ([]string, error) {
	var candidates []string
	if err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if isObservationFilename(path) {
			candidates = append(candidates, path)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("archive does not contain a supported observation file")
	}
	return candidates, nil
}

func isObservationFilename(filename string) bool {
	lower := strings.ToLower(filename)
	if strings.HasSuffix(lower, ".obs") ||
		strings.HasSuffix(lower, ".rnx") ||
		strings.HasSuffix(lower, ".crx") ||
		strings.HasSuffix(lower, ".o") {
		return true
	}
	if strings.HasSuffix(lower, ".gz") {
		return isObservationFilename(strings.TrimSuffix(lower, ".gz"))
	}
	ext := filepath.Ext(lower)
	return isHatanakaExt(ext) || isRinex2ObsExt(ext)
}

// generateBLQIfAvailable извлекает позицию из RINEX-заголовка и вызывает
// BLQService. При любой ошибке логирует предупреждение и оставляет
// files.BLQFile пустым — обработка продолжается без OTL-коррекции.
func (s *MeasurementService) generateBLQIfAvailable(obsPath, taskID string, files *ProcessingFiles) {
	if s.blq == nil {
		return
	}
	lat, lon, found := s.rinexParser.ParseApproxPosition(obsPath)
	if !found {
		s.logger.Warnf("[%s] APPROX POSITION XYZ отсутствует или нулевая в %s — BLQ пропущен", taskID, obsPath)
		return
	}
	marker := s.rinexParser.ParseMarkerName(obsPath)
	if marker == "" {
		marker = "ROVER"
	}
	blqFile, err := s.blq.GenerateBLQ(marker, lat, lon, taskID)
	if err != nil {
		s.logger.Warnf("[%s] BLQ не сгенерирован: %v", taskID, err)
		return
	}
	files.BLQFile = blqFile
}

// parseResult парсит результаты обработки и находит лучшее решение
func (s *MeasurementService) parseResult(
	outputData []byte,
	taskID string,
	login string,
	config *model.UserProcessingConfig,
) *model.ProcessingResult {
	result := &model.ProcessingResult{
		TaskID:         taskID,
		UserLogin:      login,
		RawOutput:      string(outputData),
		FullResultFile: outputData,
		CreatedAt:      time.Now(),
	}

	lines := strings.Split(string(outputData), "\n")

	type Solution struct {
		Line   string
		Lat    float64
		Lon    float64
		Height float64
		Q      int
		NSat   int
		SDX    float32
		SDY    float32
		SDZ    float32
	}

	var solutions []Solution
	var absoluteLastSolution *Solution // Самая последняя валидная строка

	// Счетчики для статистики внутри файла
	var totalEpochs int
	var fixEpochs int
	var maxNSat int // Максимальное количество спутников за всю сессию

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "%") || strings.HasPrefix(line, "#") {
			continue
		}

		fields := strings.Fields(line)
		if len(fields) < 7 {
			continue
		}

		var sol Solution
		sol.Line = line

		if len(fields) >= 5 {
			fmt.Sscanf(fields[2], "%f", &sol.Lat)
			fmt.Sscanf(fields[3], "%f", &sol.Lon)
			fmt.Sscanf(fields[4], "%f", &sol.Height)
		}

		if len(fields) >= 6 {
			fmt.Sscanf(fields[5], "%d", &sol.Q)
		}

		if len(fields) >= 7 {
			fmt.Sscanf(fields[6], "%d", &sol.NSat)
		}

		if sol.NSat > maxNSat {
			maxNSat = sol.NSat
		}

		if len(fields) >= 8 {
			var sdx float64
			fmt.Sscanf(fields[7], "%f", &sdx)
			sol.SDX = float32(sdx)
		}
		if len(fields) >= 9 {
			var sdy float64
			fmt.Sscanf(fields[8], "%f", &sdy)
			sol.SDY = float32(sdy)
		}
		if len(fields) >= 10 {
			var sdz float64
			fmt.Sscanf(fields[9], "%f", &sdz)
			sol.SDZ = float32(sdz)
		}

		solutions = append(solutions, sol)
		absoluteLastSolution = &sol // ВСЕГДА обновляем на последнюю валидную строку

		// Считаем статистику внутри файла
		if sol.Q == 1 || sol.Q == 6 {
			totalEpochs++
			if sol.Q == 1 {
				fixEpochs++
			}
		}
	}

	// Вычисляем процент FIX внутри файла
	if totalEpochs > 0 {
		result.FixRate = float32(float64(fixEpochs) / float64(totalEpochs) * 100)
		s.logger.Infof("File %s: FIX rate = %.1f%% (%d/%d epochs)",
			taskID, result.FixRate, fixEpochs, totalEpochs)
	}

	// For PPP, prefer the latest ambiguity-fixed solution when one exists;
	// otherwise return the latest float solution.
	var bestSolution *Solution
	for i := len(solutions) - 1; i >= 0; i-- {
		if solutions[i].Q == 1 {
			bestSolution = &solutions[i]
			s.logger.Infof("Selected latest FIX solution (Q=1) at epoch %d", i+1)
			break
		}
	}
	if bestSolution == nil {
		for i := len(solutions) - 1; i >= 0; i-- {
			if solutions[i].Q == 6 {
				bestSolution = &solutions[i]
				s.logger.Infof("Selected latest FLOAT solution (Q=6) at epoch %d", i+1)
				break
			}
		}
	}

	// Если ничего не найдено, берем последнее решение
	if bestSolution == nil && absoluteLastSolution != nil {
		bestSolution = absoluteLastSolution
		s.logger.Infof("Using absolute last solution with Q=%d", bestSolution.Q)
	}

	// Заполняем результат из лучшего решения
	if bestSolution != nil {
		result.Latitude = bestSolution.Lat
		result.Longitude = bestSolution.Lon
		result.Height = bestSolution.Height
		result.Q = bestSolution.Q
		result.NSat = maxNSat // максимум за всю сессию, не последнее значение
		result.SDX = bestSolution.SDX
		result.SDY = bestSolution.SDY
		result.SDZ = bestSolution.SDZ
	}

	// ВСЕГДА сохраняем последнюю строку решения (последнюю эпоху)
	if absoluteLastSolution != nil {
		result.LastSolutionLine = absoluteLastSolution.Line
		s.logger.Infof("Saved last solution line: Q=%d, Lat=%.8f, Lon=%.8f",
			absoluteLastSolution.Q, absoluteLastSolution.Lat, absoluteLastSolution.Lon)
	}

	// Определяем тип файла
	if config.Mode == model.ModeStatic {
		result.FileType = "static"
	} else {
		result.FileType = "kinematic"
	}

	return result
}

// SubmitForPPP создаёт задачу PPP (PPP-static, все прецизионные продукты) и запускает её асинхронно.
// Возвращает taskID немедленно. Используется сервисом калибровки.
func (s *MeasurementService) SubmitForPPP(ctx context.Context, login string, fileData []byte, filename string) (string, error) {
	taskID := uuid.NewString()
	cfg := model.DefaultConfig(model.MethodPPP)
	cfg.DeviceType = "mobile"

	now := time.Now()
	task := &model.ProcessingTask{
		ID:        taskID,
		UserLogin: login,
		Filename:  filename,
		Config:    cfg,
		Status:    model.StatusPending,
		CreatedAt: now,
	}
	if err := s.taskStorage.CreateTask(task); err != nil {
		return "", fmt.Errorf("create ppp task: %w", err)
	}

	go func() {
		if err := s.ProcessMeasurement(ctx, taskID, login, &cfg, fileData, filename); err != nil {
			s.logger.Errorf("calibration PPP task %s: %v", taskID, err)
		}
	}()
	return taskID, nil
}

// handleError обрабатывает ошибку
func (s *MeasurementService) handleError(taskID, login, errMsg string) {
	s.logger.Errorf("Task failed: %s - %s", taskID, errMsg)

	task := &model.ProcessingTask{
		ID:           taskID,
		Status:       model.StatusFailed,
		ErrorMessage: errMsg,
	}
	s.taskStorage.UpdateTask(task)
}
