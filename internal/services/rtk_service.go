package services

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"
)

type RTKService struct {
	rtklibPath string
	workDir    string
	logger     *zap.SugaredLogger
}

func NewRTKService(rtklibPath, workDir string, logger *zap.SugaredLogger) *RTKService {
	return &RTKService{
		rtklibPath: rtklibPath,
		workDir:    workDir,
		logger:     logger,
	}
}

// absPath возвращает абсолютный путь. Если путь уже абсолютный — возвращает как есть.
func absPath(p string) string {
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return abs
}

func (r *RTKService) statPath(taskID string) string {
	return absPath(filepath.Join(r.workDir, taskID, "residuals.stat"))
}

func (r *RTKService) warnMissingStat(statFile, solverName string) {
	if _, err := os.Stat(statFile); err != nil {
		r.logger.Warnf("%s completed but residual stat file was not created: %s (%v)", solverName, statFile, err)
	}
}

const (
	binRnx2rtkp     = "rnx2rtkp"
	binRnx2rtkPhone = "rnx2rtkpPhone"
	binSppostls     = "sppostls"
)

// solverBinary выбирает бинарь обработки по типу устройства:
// "mobile" (смартфон) → rnx2rtkPhone, всё остальное → rnx2rtkp.
// Если rnx2rtkPhone на сервере отсутствует — откатываемся на rnx2rtkp,
// чтобы обработка не падала целиком.
func (r *RTKService) solverBinary(deviceType string) string {
	name := binRnx2rtkp
	if strings.EqualFold(deviceType, "mobile") {
		phone := absPath(filepath.Join(r.rtklibPath, binRnx2rtkPhone))
		if _, err := os.Stat(phone); err == nil {
			return phone
		}
		r.logger.Warnf("%s не найден в %s — используем %s", binRnx2rtkPhone, r.rtklibPath, binRnx2rtkp)
	}
	return absPath(filepath.Join(r.rtklibPath, name))
}

// calibrationSolverBinary selects the smartphone static batch-LS handler when
// it is present in the configured RTKLIB directory on the server.
func (r *RTKService) calibrationSolverBinary() string {
	sppostls := absPath(filepath.Join(r.rtklibPath, binSppostls))
	if _, err := os.Stat(sppostls); err == nil {
		return sppostls
	}
	r.logger.Warnf("%s не найден в %s — используем мобильный RTKLIB fallback", binSppostls, r.rtklibPath)
	return r.solverBinary("mobile")
}

// ProcessPPP запускает PPP обработку с использованием точных файлов.
// deviceType выбирает бинарь: "mobile" → rnx2rtkPhone, иначе rnx2rtkp.
func (r *RTKService) ProcessPPP(roverObs, navFile, sp3File, clkFile, configPath, taskID, deviceType string) (string, error) {
	for _, input := range []struct{ name, path string }{
		{"observation", roverObs}, {"navigation", navFile},
		{"SP3", sp3File}, {"CLK", clkFile}, {"config", configPath},
	} {
		if strings.TrimSpace(input.path) == "" {
			return "", fmt.Errorf("PPP: missing %s file path", input.name)
		}
		info, err := os.Stat(absPath(input.path))
		if err != nil {
			return "", fmt.Errorf("PPP: %s file %s: %w", input.name, input.path, err)
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return "", fmt.Errorf("PPP: invalid or empty %s file: %s", input.name, input.path)
		}
	}

	taskDir := filepath.Join(r.workDir, taskID)
	if err := os.MkdirAll(taskDir, 0755); err != nil {
		return "", fmt.Errorf("PPP task directory: %w", err)
	}
	outputFile := absPath(filepath.Join(taskDir, "output.pos"))
	statFile := r.statPath(taskID)
	if err := os.Remove(outputFile); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("PPP: remove previous output: %w", err)
	}

	args := []string{
		"-k", absPath(configPath),
		"-c", "-y", "2", "-x", "3", "-stat", statFile,
		"-o", outputFile,
		absPath(roverObs), absPath(navFile), absPath(sp3File), absPath(clkFile),
	}
	binPath := r.solverBinary(deviceType)
	r.logger.Infof("Running PPP: %s %s", binPath, strings.Join(args, " "))
	startTime := time.Now()

	var stdout, stderr bytes.Buffer
	completed := false
	diagnosticDir := absPath(filepath.Join(r.workDir, "_diagnostics", taskID))
	// Preserve diagnostics before MeasurementService removes the task directory.
	defer func() {
		if completed {
			return
		}
		if err := os.MkdirAll(diagnosticDir, 0755); err != nil {
			r.logger.Errorf("PPP diagnostics directory: %v", err)
			return
		}
		for _, item := range []struct{ src, name string }{
			{absPath(configPath), "processing.conf"},
			{outputFile, "output.pos"},
			{outputFile + ".trace", "output.pos.trace"},
			{outputFile + ".stat", "output.pos.stat"},
			{statFile, "residuals.stat"},
		} {
			data, err := os.ReadFile(item.src)
			if err != nil {
				continue
			}
			if err := os.WriteFile(filepath.Join(diagnosticDir, item.name), data, 0644); err != nil {
				r.logger.Errorf("PPP diagnostic save %s: %v", item.name, err)
			}
		}
		log := "stdout:\n" + stdout.String() + "\nstderr:\n" + stderr.String()
		if err := os.WriteFile(filepath.Join(diagnosticDir, "solver.log"), []byte(log), 0644); err != nil {
			r.logger.Errorf("PPP solver log save: %v", err)
		}
		r.logger.Errorf("PPP failed: task=%s; diagnostics=%s", taskID, diagnosticDir)
	}()
	cmd := exec.Command(binPath, args...)
	cmd.Dir = filepath.Dir(binPath)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("Ошибка запуска решателя PPP: %w. Диагностика сохранена", err)
	}

	data, err := os.ReadFile(outputFile)
	if err != nil {
		return "", fmt.Errorf("Решатель PPP не создал файл координат. Диагностика сохранена")
	}
	hasSolution := false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "%") && !strings.HasPrefix(line, "#") {
			hasSolution = true
			break
		}
	}
	if !hasSolution {
		return "", fmt.Errorf("Решатель PPP завершился без координат. Диагностика сохранена")
	}

	r.logger.Infof("PPP completed in %.2f seconds, output: %s", time.Since(startTime).Seconds(), outputFile)
	r.warnMissingStat(statFile, filepath.Base(binPath))
	completed = true
	return outputFile, nil
}

// ProcessRelative запускает относительную обработку (DGPS/RTK).
// deviceType выбирает бинарь: "mobile" → rnx2rtkPhone, иначе rnx2rtkp.
func (r *RTKService) ProcessRelative(roverObs, baseObs, navFile, configPath, taskID, deviceType string) (string, error) {
	taskDir := filepath.Join(r.workDir, taskID)
	os.MkdirAll(taskDir, 0755)
	outputFile := absPath(filepath.Join(taskDir, "output.pos"))
	statFile := r.statPath(taskID)

	args := []string{
		"-k", absPath(configPath),
		"-c",
		"-y", "2",
		"-stat", statFile,
		"-o", outputFile,
		absPath(roverObs),
	}

	if baseObs != "" {
		args = append(args, absPath(baseObs))
	}

	if navFile != "" {
		args = append(args, absPath(navFile))
	}

	binPath := r.solverBinary(deviceType)
	r.logger.Infof("Running Relative positioning: %s %s", binPath, strings.Join(args, " "))

	cmd := exec.Command(binPath, args...)
	cmd.Dir = filepath.Dir(binPath)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	startTime := time.Now()
	err := cmd.Run()
	duration := time.Since(startTime).Seconds()

	if err != nil {
		r.logger.Errorf("%s failed: %v, stderr: %s", filepath.Base(binPath), err, stderr.String())
		return "", fmt.Errorf("Relative processing failed: %w", err)
	}

	r.logger.Infof("Relative positioning completed in %.2f seconds, output: %s", duration, outputFile)
	r.warnMissingStat(statFile, filepath.Base(binPath))

	return outputFile, nil
}

// ProcessAbsolute запускает абсолютное позиционирование (SPP).
// deviceType выбирает бинарь: "mobile" → rnx2rtkPhone, иначе rnx2rtkp.
func (r *RTKService) ProcessAbsolute(roverObs, navFile, configPath, taskID, deviceType string) (string, error) {
	taskDir := filepath.Join(r.workDir, taskID)
	os.MkdirAll(taskDir, 0755)
	outputFile := absPath(filepath.Join(taskDir, "output.pos"))
	statFile := r.statPath(taskID)

	args := []string{
		"-k", absPath(configPath),
		"-c",
		"-y", "2",
		"-stat", statFile,
		"-o", outputFile,
		absPath(roverObs),
	}

	if navFile != "" {
		args = append(args, absPath(navFile))
	}

	binPath := r.solverBinary(deviceType)
	r.logger.Infof("Running Absolute positioning: %s %s", binPath, strings.Join(args, " "))

	cmd := exec.Command(binPath, args...)
	cmd.Dir = filepath.Dir(binPath)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	startTime := time.Now()
	err := cmd.Run()
	duration := time.Since(startTime).Seconds()

	solverName := filepath.Base(binPath)
	if err != nil {
		r.logger.Errorf("%s failed: %v\nstdout: %s\nstderr: %s", solverName, err, stdout.String(), stderr.String())
		return "", fmt.Errorf("Absolute processing failed: %w", err)
	}

	if out := stdout.String() + stderr.String(); out != "" {
		r.logger.Debugf("%s output: %s", solverName, out)
	}

	if _, statErr := os.Stat(outputFile); os.IsNotExist(statErr) {
		r.logger.Warnf("%s exited 0 but produced no output file (no solutions). stdout: %s stderr: %s",
			solverName, stdout.String(), stderr.String())
		return "", nil
	}

	r.logger.Infof("Absolute positioning completed in %.2f seconds, output: %s", duration, outputFile)
	r.warnMissingStat(statFile, solverName)

	return outputFile, nil
}

// ProcessWithConfig общий метод для запуска с любым конфигом
func (r *RTKService) ProcessWithConfig(configPath, rinexPath, taskID string) (string, error) {
	taskDir := filepath.Join(r.workDir, taskID)
	os.MkdirAll(taskDir, 0755)
	outputFile := absPath(filepath.Join(taskDir, "output.pos"))
	statFile := r.statPath(taskID)

	args := []string{
		"-k", absPath(configPath),
		"-c",
		"-y", "2",
		"-stat", statFile,
		"-o", outputFile,
		absPath(rinexPath),
	}

	r.logger.Infof("Running rnx2rtkp with config: %s", configPath)

	binPath := absPath(filepath.Join(r.rtklibPath, "rnx2rtkp"))
	cmd := exec.Command(binPath, args...)
	cmd.Dir = filepath.Dir(binPath)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		r.logger.Errorf("rnx2rtkp failed: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
		return "", fmt.Errorf("processing failed: %w", err)
	}

	if out := stdout.String() + stderr.String(); out != "" {
		r.logger.Debugf("rnx2rtkp output: %s", out)
	}

	if _, statErr := os.Stat(outputFile); os.IsNotExist(statErr) {
		r.logger.Warnf("rnx2rtkp exited 0 but produced no output file (no solutions). stdout: %s stderr: %s",
			stdout.String(), stderr.String())
		return "", nil
	}
	r.warnMissingStat(statFile, filepath.Base(binPath))

	return outputFile, nil
}
