package services

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"collaborative/internal/model"
	"collaborative/internal/telemetry"
)

// Callbacks keep the fallback policy testable without downloading live products.
type pppFallbackOps struct {
	cnes  func() (*PPPProductSet, error)
	pair  func() (string, string, string, error)
	orbit func() (string, error)
	clock func() (string, error)
	solve func(model.UserProcessingConfig, ProcessingFiles) (string, error)
}

func (s *MeasurementService) processPPPWithFallback(ctx context.Context, taskID string, date time.Time, config *model.UserProcessingConfig, files *ProcessingFiles, rinex, antenna string) (string, error) {
	ops := pppFallbackOps{
		cnes:  func() (*PPPProductSet, error) { return s.downloader.DownloadCNESPPPProducts(date, taskID, true) },
		pair:  func() (string, string, string, error) { return s.downloader.downloadPreciseOrbitClock(date, taskID) },
		orbit: func() (string, error) { return s.downloader.DownloadPreciseEphemeris(date, taskID) },
		clock: func() (string, error) { return s.downloader.DownloadPreciseClock(date, taskID) },
		solve: func(cfg model.UserProcessingConfig, inputs ProcessingFiles) (string, error) {
			// A retry must never inherit coordinates or residuals from a failed run.
			taskDir := filepath.Join(s.rtk.workDir, taskID)
			for _, pattern := range []string{"output.pos*", "residuals*.stat"} {
				paths, err := filepath.Glob(filepath.Join(taskDir, pattern))
				if err != nil {
					return "", err
				}
				for _, path := range paths {
					if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
						return "", err
					}
				}
			}
			telemetry.Default.SetStage(taskID, "configuring")
			path, err := s.configGen.GenerateConfig(cfg, taskID, date, &inputs, rinex, antenna)
			if err != nil {
				return "", err
			}
			telemetry.Default.SetStage(taskID, "calculating")
			if cfg.Method == model.MethodSingle {
				return s.rtk.ProcessAbsolute(rinex, inputs.NavigationFile, path, taskID, cfg.DeviceType)
			}
			return s.rtk.ProcessPPP(rinex, inputs.NavigationFile, inputs.EphemerisFile, inputs.ClockFile, path, taskID, cfg.DeviceType)
		},
	}
	return runPPPFallback(ctx, *config, files, ops)
}

func runPPPFallback(ctx context.Context, requested model.UserProcessingConfig, files *ProcessingFiles, ops pppFallbackOps) (string, error) {
	var attempts []string
	attempt := func(cfg model.UserProcessingConfig, inputs ProcessingFiles, method, products, warning string) (string, bool, error) {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		path, err := ops.solve(cfg, inputs)
		var data []byte
		if err == nil {
			data, err = os.ReadFile(path)
			if err == nil && (!hasValidPosition(data) || (cfg.Method == model.MethodPPP && !hasPositionQuality(data, 1) && !hasPositionQuality(data, 6))) {
				err = fmt.Errorf("нет допустимых координат")
			}
		}
		if err != nil {
			attempts = append(attempts, method+": "+err.Error())
			return "", false, nil
		}
		// A successful AR run may contain only float epochs. Report what was obtained.
		if method == "PPP-AR" && !hasPositionQuality(data, 1) {
			method = "PPP float"
			warning += " Фиксация неоднозначностей не достигнута; получено float-решение."
		}
		info := model.ProcessingInfo{Method: method, Products: products, Warning: warning, Attempts: attempts}
		meta, err := json.Marshal(info)
		if err != nil {
			return "", false, err
		}
		data = append([]byte(model.ProcessingInfoPrefix+string(meta)+"\n"), data...)
		if err := os.WriteFile(path, data, 0644); err != nil {
			return "", false, err
		}
		*files = inputs
		return path, true, nil
	}
	base := *files
	// Never carry independent CAS/CODE DCB or biases from an earlier attempt
	// into another clock datum. GRG code and phase OSBs come from its own BIA.
	base.DCBFile, base.BIAFile, base.ERPFile, base.AttitudeFile = "", "", "", ""
	requested.UseDCB = false
	cfg := requested
	if err := ctx.Err(); err != nil {
		return "", err
	}
	products, err := ops.cnes()
	if err == nil && products != nil {
		inputs := base
		inputs.EphemerisFile, inputs.ClockFile = products.EphemerisFile, products.ClockFile
		inputs.BIAFile, inputs.ERPFile = products.BIAFile, products.ERPFile
		inputs.AttitudeFile = products.AttitudeFile
		cfg.UseOSB = inputs.BIAFile != ""
		method := "PPP-AR"
		if cfg.ARMode == model.AROff {
			method = "PPP float"
		}
		warning := "Кодовые и фазовые OSB — из того же комплекта GRG; отдельные DCB CAS/CODE не применяются. Финальные согласованные продукты. Точность зависит также от наблюдений и сходимости; статус FIX и формальные СКП не гарантируют абсолютную точность."
		if path, ok, err := attempt(cfg, inputs, method, products.Series, warning); ok || err != nil {
			return path, err
		}
		// Retry the same products without AR before looking for other products.
		if cfg.ARMode != model.AROff {
			cfg.ARMode = model.AROff
			if path, ok, err := attempt(cfg, inputs, "PPP float", products.Series, warning+" PPP-AR не дал координат, фиксация отключена."); ok || err != nil {
				return path, err
			}
		}
	} else {
		attempts = append(attempts, fmt.Sprintf("Комплект PPP-AR недоступен: %v", err))
	}
	cfg = requested
	cfg.ARMode, cfg.UseOSB = model.AROff, false
	cfg.UsePreciseEphemeris, cfg.UsePreciseClock = true, true
	if err := ctx.Err(); err != nil {
		return "", err
	}
	sp3, clk, source, err := ops.pair()
	if err == nil && sp3 != "" && clk != "" {
		inputs := base
		inputs.EphemerisFile, inputs.ClockFile = sp3, clk
		if path, ok, err := attempt(cfg, inputs, "PPP float", source, preciseProductWarning(source)); ok || err != nil {
			return path, err
		}
	} else {
		attempts = append(attempts, fmt.Sprintf("Согласованная пара SP3/CLK недоступна: %v", err))
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	sp3, orbitErr := ops.orbit()
	clk, clockErr := ops.clock()
	if orbitErr == nil && clockErr == nil && sp3 != "" && clk != "" {
		inputs := base
		inputs.EphemerisFile, inputs.ClockFile = sp3, clk
		if path, ok, err := attempt(cfg, inputs, "PPP float", "SP3/CLK: согласованность и серия не подтверждены (включая возможные Ultra-Rapid)", "Отдельные DCB/OSB не применяются: согласованность с часами не подтверждена. Согласованность орбит и часов не подтверждена; возможны систематические ошибки, не отражённые в СКП. Фиксация неоднозначностей отключена. Результат предварительный, рекомендуется повторить расчёт с согласованными финальными продуктами."); ok || err != nil {
			return path, err
		}
	} else {
		attempts = append(attempts, fmt.Sprintf("Отдельные SP3/CLK недоступны: орбиты=%v, часы=%v", orbitErr, clockErr))
	}
	// Preserve receiver and antenna settings, but reset all precision-specific options.
	cfg = requested
	cfg.Method, cfg.Frequency = model.MethodSingle, model.FreqL1
	cfg.ARMode, cfg.IonoModel, cfg.TropModel = model.AROff, model.IonoBRDC, model.TropSAAS
	cfg.UsePreciseEphemeris, cfg.UsePreciseClock, cfg.UseOSB = false, false, false
	cfg.UseDCB, cfg.UseERP, cfg.TideCorr = false, false, false
	inputs := ProcessingFiles{NavigationFile: base.NavigationFile}
	if path, ok, err := attempt(cfg, inputs, "SPP", "BRDC — широковещательные эфемериды", "PPP не дал координат. Получено решение абсолютным геометрическим методом (SPP) с пониженной точностью; возможны ошибки в метры и более. Для точных работ повторите обработку с прецизионными продуктами."); ok || err != nil {
		return path, err
	}
	return "", fmt.Errorf("Не удалось получить решение даже абсолютным геометрическим методом (SPP). Причины попыток: %s", strings.Join(attempts, "; "))
}

func preciseProductWarning(source string) string {
	warning := "Отдельные DCB/OSB не применяются: согласованность с выбранными часами не подтверждена. Фиксация неоднозначностей отключена. Точность зависит от наблюдений и сходимости; формальные СКП не учитывают все систематические ошибки."
	switch {
	case strings.Contains(source, "ULTRA"):
		return "Использованы Ultra-Rapid продукты, которые могут включать прогнозную часть. Решение предварительное; рекомендуется пересчёт с финальными продуктами. " + warning
	case strings.Contains(source, "RAPID"):
		return "Использованы Rapid продукты. Рекомендуется пересчёт с финальными продуктами. " + warning
	case strings.Contains(source, "FINAL"):
		return "Использованы финальные согласованные орбиты и часы. " + warning
	default:
		return "Серия продуктов не подтверждена. Решение предварительное. " + warning
	}
}

// Validate numeric LLH, quality, satellites and epoch, rather than accepting any
// non-comment line (or a header-only file) as a successful fallback.
func validPositionFields(line string) []string {
	f := strings.Fields(line)
	if len(f) < 7 || strings.HasPrefix(f[0], "%") || strings.HasPrefix(f[0], "#") {
		return nil
	}
	if _, err := time.Parse("2006/01/02 15:04:05", f[0]+" "+f[1]); err != nil {
		return nil
	}
	for i := 2; i <= 4; i++ {
		v, err := strconv.ParseFloat(f[i], 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || (i == 2 && math.Abs(v) > 90) || (i == 3 && math.Abs(v) > 180) {
			return nil
		}
	}
	q, err := strconv.Atoi(f[5])
	if err != nil || q < 1 || q > 6 {
		return nil
	}
	ns, err := strconv.Atoi(f[6])
	if err != nil || ns < 1 {
		return nil
	}
	return f
}
func hasValidPosition(data []byte) bool {
	for _, line := range strings.Split(string(data), "\n") {
		if validPositionFields(line) != nil {
			return true
		}
	}
	return false
}
func hasPositionQuality(data []byte, q int) bool {
	for _, line := range strings.Split(string(data), "\n") {
		f := validPositionFields(line)
		if f != nil && f[5] == strconv.Itoa(q) {
			return true
		}
	}
	return false
}
