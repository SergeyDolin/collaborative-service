package services

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

const (
	cddisHost = "gdc.cddis.eosdis.nasa.gov"
	ftpUser   = "anonymous"
	ftpPass   = "anonymous"
)

type FileDownloader struct {
	workDir string
	client  *http.Client
	logger  *zap.SugaredLogger
}

// Локи скачивания — на уровне пакета, а не экземпляра: FileDownloader
// создаётся в нескольких местах (container, measurement_handler), но кэш на
// диске у них общий, поэтому и дедупликация параллельных загрузок должна быть
// общей.
var (
	downloadLocksMu sync.Mutex
	downloadLocks   = make(map[string]*sync.Mutex)
)

func (d *FileDownloader) downloadFTP(remotePath, destPath string) error {
	url := fmt.Sprintf("ftp://%s:21%s", cddisHost, remotePath)
	d.logger.Infof("FTP download: %s", url)

	if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
		return err
	}

	cmd := exec.Command("curl",
		"--ssl-reqd",
		"-u", ftpUser+":"+ftpPass,
		"--silent",
		"--show-error",
		"--output", destPath,
		url,
	)

	if out, err := cmd.CombinedOutput(); err != nil {
		os.Remove(destPath)
		return fmt.Errorf("curl FTP %s: %w: %s", url, err, strings.TrimSpace(string(out)))
	}

	info, err := os.Stat(destPath)
	if err != nil {
		return fmt.Errorf("FTP stat failed %s: %w", destPath, err)
	}
	if info.Size() == 0 {
		os.Remove(destPath)
		return fmt.Errorf("FTP: empty file at %s", remotePath)
	}

	d.logger.Infof("FTP downloaded %s (%d bytes)", destPath, info.Size())
	return nil
}

func NewFileDownloader(workDir string, logger *zap.SugaredLogger) *FileDownloader {
	return &FileDownloader{
		workDir: workDir,
		client: &http.Client{
			Timeout: 5 * time.Minute,
		},
		logger: logger,
	}
}

// lockFor возвращает мьютекс, закреплённый за ключом (например "sp3_20260714").
// Используется, чтобы несколько задач за один день не скачивали один и тот
// же суточный продукт параллельно — вторая задача дождётся первой и
// получит уже закэшированный файл.
func (d *FileDownloader) lockFor(key string) *sync.Mutex {
	downloadLocksMu.Lock()
	defer downloadLocksMu.Unlock()
	l, ok := downloadLocks[key]
	if !ok {
		l = &sync.Mutex{}
		downloadLocks[key] = l
	}
	return l
}

// cacheDateDir возвращает (и создаёт) директорию однодневного кэша для
// продуктов, не зависящих от станции (BRDC/SP3/CLK/ERP/DCB/BIA): все задачи
// за один день переиспользуют одни и те же файлы вместо повторного скачивания.
func (d *FileDownloader) cacheDateDir(date time.Time) (string, error) {
	dir := filepath.Join(d.workDir, "_cache", date.Format("20060102"))
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	return dir, nil
}

// StartCacheGC периодически удаляет директории однодневного кэша, к которым
// давно не обращались (maxAge). Продукты IGS за прошедшие дни неизменны, но
// хранить их вечно не нужно — диск не резиновый.
func (d *FileDownloader) StartCacheGC(ctx context.Context, every, maxAge time.Duration) {
	go func() {
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				d.gcCache(maxAge)
			}
		}
	}()
}

func (d *FileDownloader) gcCache(maxAge time.Duration) {
	root := filepath.Join(d.workDir, "_cache")
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		// mtime каталога обновляется при каждой записи файла в него, поэтому
		// каталог старше maxAge гарантированно не участвует в активной загрузке.
		info, err := e.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		path := filepath.Join(root, e.Name())
		if err := os.RemoveAll(path); err != nil {
			d.logger.Warnf("cache GC: не удалось удалить %s: %v", path, err)
		} else {
			d.logger.Infof("cache GC: удалён устаревший кэш %s", path)
		}
	}
}

// withCache проверяет, есть ли уже непустой файл finalPath; если да —
// возвращает его сразу. Иначе выполняет produce() под блокировкой cacheKey.
func (d *FileDownloader) withCache(cacheKey, finalPath string, produce func() (string, error)) (string, error) {
	lock := d.lockFor(cacheKey)
	lock.Lock()
	defer lock.Unlock()

	if info, err := os.Stat(finalPath); err == nil && info.Size() > 0 {
		d.logger.Infof("[cache hit] %s: %s", cacheKey, finalPath)
		return finalPath, nil
	}

	return produce()
}

// getYearDay возвращает год и день года (DOY)
func getYearDay(date time.Time) (year int, doy int) {
	year = date.Year()
	doy = date.YearDay()
	return
}

// getGPSWeekAndDOW возвращает GPS неделю и день недели (0=вс ... 6=сб).
// Продукты IGS на BKG хранятся в папках по GPS неделе: /IGS/products/WWWW/
// Это КРИТИЧЕСКИ отличается от структуры BRDC (/IGS/BRDC/YYYY/DDD/).
func getGPSWeekAndDOW(date time.Time) (week int, dow int) {
	gpsEpoch := time.Date(1980, 1, 6, 0, 0, 0, 0, time.UTC)
	days := int(date.UTC().Sub(gpsEpoch).Hours() / 24)
	week = days / 7
	dow = days % 7
	return
}

// ultraRapidIssue описывает выпуск Ultra-Rapid продукта.
// Ultra-Rapid обновляется 4 раза в сутки (00/06/12/18 UTC) и покрывает 48 часов
// (первые ~24ч — наблюдённая часть, вторые ~24ч — прогноз). Для обработки
// PPP/PPP-AR день-в-день нужен файл, чей 48-часовой интервал перекрывает
// целевой день; такой файл — это выпуск текущего дня в 00 UTC либо любой
// выпуск предыдущего дня.
type ultraRapidIssue struct {
	year int // год выпуска
	doy  int // DOY выпуска
	hour int // час выпуска (00, 06, 12, 18)
}

// ultraRapidIssues возвращает выпуски Ultra-Rapid для целевой даты date,
// упорядоченные от самого свежего к самому старому. Первым идёт выпуск,
// изданный в самое позднее допустимое время — он содержит максимальный
// объём фактических (не прогнозных) данных для даты наблюдения.
func ultraRapidIssues(date time.Time) []ultraRapidIssue {
	d0 := date.UTC().Truncate(24 * time.Hour)
	dPrev := d0.AddDate(0, 0, -1)
	hours := []int{18, 12, 6, 0}

	issues := make([]ultraRapidIssue, 0, 8)
	// Выпуск текущего дня в 00 UTC — единственный выпуск дня наблюдения,
	// у которого весь целевой день попадает в наблюдённую половину окна.
	y0, doy0 := d0.Year(), d0.YearDay()
	issues = append(issues, ultraRapidIssue{year: y0, doy: doy0, hour: 0})
	// Затем выпуски предыдущего дня — сначала самый свежий (18 UTC).
	yP, doyP := dPrev.Year(), dPrev.YearDay()
	for _, h := range hours {
		issues = append(issues, ultraRapidIssue{year: yP, doy: doyP, hour: h})
	}
	return issues
}

// getWeekSunday возвращает год и DOY воскресенья (начала GPS-недели).
// Файлы ERP нового формата (IGS0OPSFIN/IGS0OPSRAP) используют DOY воскресенья,
// а не DOY дня наблюдения. Воскресенье может быть в другом году (например,
// наблюдение 2025-01-01 → воскресенье 2024-12-29, DOY=364).
func getWeekSunday(date time.Time) (year int, doy int) {
	gpsEpoch := time.Date(1980, 1, 6, 0, 0, 0, 0, time.UTC)
	days := int(date.UTC().Sub(gpsEpoch).Hours() / 24)
	dow := days % 7
	sunday := date.UTC().AddDate(0, 0, -dow).Truncate(24 * time.Hour)
	return sunday.Year(), sunday.YearDay()
}

// DownloadBroadcastEphemeris скачивает широковещательные эфемериды (BRDC).
// Структура: /IGS/BRDC/YYYY/DDD/ — по году и DOY (не GPS неделя!)
func (d *FileDownloader) DownloadBroadcastEphemeris(date time.Time, taskID string) (string, error) {
	year, doy := getYearDay(date)

	cacheDir, err := d.cacheDateDir(date)
	if err != nil {
		return "", fmt.Errorf("cache dir: %w", err)
	}
	unpacked := filepath.Join(cacheDir, "brdc.rnx")
	cacheKey := "brdc_" + date.Format("20060102")

	return d.withCache(cacheKey, unpacked, func() (string, error) {
		localFile := unpacked + ".gz"
		url := fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/BRDC/%d/%03d/BRDC00WRD_R_%d%03d0000_01D_MN.rnx.gz",
			year, doy, year, doy)

		if err := d.downloadFile(url, localFile); err != nil {
			d.logger.Warnf("[%s] Failed to download BRDC from BKG: %v, trying CDDIS...", taskID, err)
			// Reuse anonymous FTPS, as for precise products. HTTPS may return
			// an Earthdata login page rather than the navigation archive.
			remote := fmt.Sprintf("/gnss/data/daily/%d/%03d/%02dp/BRDC00IGS_R_%d%03d0000_01D_MN.rnx.gz",
				year, doy, year%100, year, doy)
			if err := d.downloadFTP(remote, localFile); err != nil {
				return "", fmt.Errorf("failed to download broadcast ephemeris via CDDIS FTPS: %w", err)
			}
		}

		if err := d.gunzipFile(localFile, unpacked); err != nil {
			return "", fmt.Errorf("failed to unpack broadcast ephemeris: %w", err)
		}

		d.logger.Infof("[%s] Downloaded broadcast ephemeris: %s", taskID, unpacked)
		os.Remove(localFile)
		return unpacked, nil
	})
}

// DownloadPreciseEphemeris скачивает точные эфемериды SP3 для PPP.
// Структура: /IGS/products/WWWW/ — по GPS неделе (не год/DOY!)
// Новый формат имён (с ~недели 2238, ноябрь 2022): IGS0OPSFIN_YYYYDDD...
// Старый формат (до недели 2238): igs{week}{dow}.sp3.gz / igr{week}{dow}.sp3.gz
func (d *FileDownloader) DownloadPreciseEphemeris(date time.Time, taskID string) (string, error) {
	week, dow := getGPSWeekAndDOW(date)
	year, doy := getYearDay(date)

	cacheDir, err := d.cacheDateDir(date)
	if err != nil {
		return "", fmt.Errorf("cache dir: %w", err)
	}
	unpacked := filepath.Join(cacheDir, "sp3.sp3")
	cacheKey := "sp3_" + date.Format("20060102")
	localFile := filepath.Join(cacheDir, "sp3.download")

	type candidate struct {
		label  string
		ftpDir string // пустая строка — использовать HTTP
		url    string
	}

	ftpWeekDir := fmt.Sprintf("/gnss/products/%d", week)

	candidates := []candidate{
		// ── Новый формат (после ~2022) ──────────────────────────────────────
		{"CDDIS_COD_FINAL", ftpWeekDir,
			fmt.Sprintf("COD0OPSFIN_%d%03d0000_01D_05M_ORB.SP3.gz", year, doy)},
		{"CDDIS_COD_RAPID", ftpWeekDir,
			fmt.Sprintf("COD0OPSRAP_%d%03d0000_01D_05M_ORB.SP3.gz", year, doy)},
		{"CDDIS_IGS_FINAL", ftpWeekDir,
			fmt.Sprintf("IGS0OPSFIN_%d%03d0000_01D_15M_ORB.SP3.gz", year, doy)},
		{"CDDIS_IGS_RAPID", ftpWeekDir,
			fmt.Sprintf("IGS0OPSRAP_%d%03d0000_01D_15M_ORB.SP3.gz", year, doy)},
		{"BKG_IGS_FINAL", "",
			fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/IGS0OPSFIN_%d%03d0000_01D_15M_ORB.SP3.gz", week, year, doy)},
		{"BKG_IGS_RAPID", "",
			fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/IGS0OPSRAP_%d%03d0000_01D_15M_ORB.SP3.gz", week, year, doy)},
	}

	// ── Ultra-Rapid: для обработки день-в-день, когда rapid ещё не вышел ──
	// Пробуем свежие выпуски (текущего дня 00 UTC, затем предыдущего 18/12/06/00).
	// Файл покрывает 48ч от момента выпуска; целевой день должен попадать
	// в наблюдённую половину. Три центра поддерживают AR из Ultra продуктов:
	//   IGS0OPSULT — базовый IGS Ultra (GPS+GLO)
	//   WUM0MGXULT — Wuhan MGEX Ultra (multi-GNSS + фазовые смещения)
	//   GFZ0OPSULT — GFZ Ultra (GPS+GLO+GAL+BDS)
	for _, u := range ultraRapidIssues(date) {
		uWeek, _ := getGPSWeekAndDOW(time.Date(u.year, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, u.doy-1))
		uWeekDir := fmt.Sprintf("/gnss/products/%d", uWeek)
		candidates = append(candidates,
			candidate{fmt.Sprintf("CDDIS_IGS_ULTRA_%02d", u.hour), uWeekDir,
				fmt.Sprintf("IGS0OPSULT_%d%03d%02d00_02D_15M_ORB.SP3.gz", u.year, u.doy, u.hour)},
			candidate{fmt.Sprintf("BKG_IGS_ULTRA_%02d", u.hour), "",
				fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/IGS0OPSULT_%d%03d%02d00_02D_15M_ORB.SP3.gz",
					uWeek, u.year, u.doy, u.hour)},
			candidate{fmt.Sprintf("CDDIS_WUM_ULTRA_%02d", u.hour), fmt.Sprintf("/gnss/products/mgex/%d", uWeek),
				fmt.Sprintf("WUM0MGXULT_%d%03d%02d00_01D_05M_ORB.SP3.gz", u.year, u.doy, u.hour)},
			candidate{fmt.Sprintf("CDDIS_GFZ_ULTRA_%02d", u.hour), uWeekDir,
				fmt.Sprintf("GFZ0OPSULT_%d%03d%02d00_02D_05M_ORB.SP3.gz", u.year, u.doy, u.hour)},
		)
	}

	candidates = append(candidates, []candidate{
		// ── CODE MGEX (AIUB Bern) — организованы по году, охватывают 2012–наст. ──
		// Используются для данных до ~2022, когда IGS ещё не перешёл на новый формат.
		{"AIUB_CODE_MGEX_FINAL", "",
			fmt.Sprintf("http://ftp.aiub.unibe.ch/CODE_MGEX/CODE/%d/COD0MGXFIN_%d%03d0000_01D_05M_ORB.SP3.gz",
				year, year, doy)},
		{"AIUB_CODE_MGEX_RAPID", "",
			fmt.Sprintf("http://ftp.aiub.unibe.ch/CODE_MGEX/CODE/%d/COD0MGXRAP_%d%03d0000_01D_05M_ORB.SP3.gz",
				year, year, doy)},
		// ── Старый формат (до ~2022, например неделя 2086) ──────────────────
		// igs = final (~2 нед. задержка), igr = rapid (~17 ч задержка)
		{"CDDIS_OLD_FINAL", ftpWeekDir,
			fmt.Sprintf("igs%d%d.sp3.Z", week, dow)},
		{"CDDIS_OLD_RAPID", ftpWeekDir,
			fmt.Sprintf("igr%d%d.sp3.Z", week, dow)},
		{"BKG_OLD_FINAL", "",
			fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/igs%d%d.sp3.gz", week, week, dow)},
		{"BKG_OLD_RAPID", "",
			fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/igr%d%d.sp3.gz", week, week, dow)},
	}...)

	return d.withCache(cacheKey, unpacked, func() (string, error) {
		var lastErr error
		for _, c := range candidates {
			var err error
			if c.ftpDir != "" {
				err = d.downloadFTP(c.ftpDir+"/"+c.url, localFile)
			} else {
				err = d.downloadFile(c.url, localFile)
			}
			if err != nil {
				d.logger.Warnf("[%s] Failed to download %s SP3: %v", taskID, c.label, err)
				lastErr = err
				continue
			}
			lastErr = nil
			break
		}
		if lastErr != nil {
			return "", fmt.Errorf("failed to download precise ephemeris: %w", lastErr)
		}

		// decompressFile определяет формат сжатия (gzip либо Unix compress) по
		// магическим байтам, а не по расширению файла.
		if err := d.decompressFile(localFile, unpacked); err != nil {
			return "", fmt.Errorf("failed to unpack SP3: %w", err)
		}

		d.logger.Infof("[%s] Downloaded precise ephemeris: %s", taskID, unpacked)
		os.Remove(localFile)
		return unpacked, nil
	})
}

// DownloadPreciseClock скачивает точные часы CLK для PPP.
// Структура та же: /IGS/products/WWWW/
// Новый формат (с ~недели 2238): IGS0OPSFIN_YYYYDDD..._CLK.CLK.gz
// Старый формат (до ~2238): igs{week}{dow}.clk.gz / igr{week}{dow}.clk.gz
func (d *FileDownloader) DownloadPreciseClock(date time.Time, taskID string) (string, error) {
	week, dow := getGPSWeekAndDOW(date)
	year, doy := getYearDay(date)

	cacheDir, err := d.cacheDateDir(date)
	if err != nil {
		return "", fmt.Errorf("cache dir: %w", err)
	}
	unpacked := filepath.Join(cacheDir, "clk.clk")
	cacheKey := "clk_" + date.Format("20060102")
	localFile := filepath.Join(cacheDir, "clk.download")

	type candidate struct {
		label  string
		ftpDir string
		url    string
	}

	ftpWeekDir := fmt.Sprintf("/gnss/products/%d", week)

	candidates := []candidate{
		// ── Новый формат (после ~2022) ──────────────────────────────────────
		{"CDDIS_COD_FINAL", ftpWeekDir,
			fmt.Sprintf("COD0OPSFIN_%d%03d0000_01D_30S_CLK.CLK.gz", year, doy)},
		{"CDDIS_COD_RAPID", ftpWeekDir,
			fmt.Sprintf("COD0OPSRAP_%d%03d0000_01D_05M_CLK.CLK.gz", year, doy)},
		{"CDDIS_IGS_FINAL", ftpWeekDir,
			fmt.Sprintf("IGS0OPSFIN_%d%03d0000_01D_30S_CLK.CLK.gz", year, doy)},
		{"CDDIS_IGS_RAPID", ftpWeekDir,
			fmt.Sprintf("IGS0OPSRAP_%d%03d0000_01D_05M_CLK.CLK.gz", year, doy)},
		{"BKG_IGS_FINAL", "",
			fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/IGS0OPSFIN_%d%03d0000_01D_30S_CLK.CLK.gz", week, year, doy)},
		{"BKG_IGS_RAPID", "",
			fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/IGS0OPSRAP_%d%03d0000_01D_05M_CLK.CLK.gz", week, year, doy)},
	}

	// ── Ultra-Rapid CLK: свежие часы для обработки день-в-день ──
	// IGS Ultra публикует часы 15-мин; WUM/GFZ MGEX Ultra — 5-мин и
	// поддерживают PPP-AR (совместимы с фазовыми смещениями того же центра).
	for _, u := range ultraRapidIssues(date) {
		uWeek, _ := getGPSWeekAndDOW(time.Date(u.year, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, u.doy-1))
		uWeekDir := fmt.Sprintf("/gnss/products/%d", uWeek)
		candidates = append(candidates,
			candidate{fmt.Sprintf("CDDIS_IGS_ULTRA_%02d", u.hour), uWeekDir,
				fmt.Sprintf("IGS0OPSULT_%d%03d%02d00_02D_15M_CLK.CLK.gz", u.year, u.doy, u.hour)},
			candidate{fmt.Sprintf("BKG_IGS_ULTRA_%02d", u.hour), "",
				fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/IGS0OPSULT_%d%03d%02d00_02D_15M_CLK.CLK.gz",
					uWeek, u.year, u.doy, u.hour)},
			candidate{fmt.Sprintf("CDDIS_WUM_ULTRA_%02d", u.hour), fmt.Sprintf("/gnss/products/mgex/%d", uWeek),
				fmt.Sprintf("WUM0MGXULT_%d%03d%02d00_01D_05M_CLK.CLK.gz", u.year, u.doy, u.hour)},
			candidate{fmt.Sprintf("CDDIS_GFZ_ULTRA_%02d", u.hour), uWeekDir,
				fmt.Sprintf("GFZ0OPSULT_%d%03d%02d00_02D_05M_CLK.CLK.gz", u.year, u.doy, u.hour)},
		)
	}

	candidates = append(candidates, []candidate{
		// ── CODE MGEX (AIUB Bern) — организованы по году, охватывают 2012–наст. ──
		{"AIUB_CODE_MGEX_FINAL", "",
			fmt.Sprintf("http://ftp.aiub.unibe.ch/CODE_MGEX/CODE/%d/COD0MGXFIN_%d%03d0000_01D_30S_CLK.CLK.gz",
				year, year, doy)},
		{"AIUB_CODE_MGEX_RAPID", "",
			fmt.Sprintf("http://ftp.aiub.unibe.ch/CODE_MGEX/CODE/%d/COD0MGXRAP_%d%03d0000_01D_30S_CLK.CLK.gz",
				year, year, doy)},
		// ── Старый формат (до ~2022, например неделя 2086) ──────────────────
		{"CDDIS_OLD_FINAL", ftpWeekDir,
			fmt.Sprintf("igs%d%d.clk_30s.Z", week, dow)},
		{"CDDIS_OLD_RAPID", ftpWeekDir,
			fmt.Sprintf("igr%d%d.clk.Z", week, dow)},
		{"BKG_OLD_FINAL", "",
			fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/igs%d%d.clk.gz", week, week, dow)},
		{"BKG_OLD_RAPID", "",
			fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/igr%d%d.clk.gz", week, week, dow)},
	}...)

	return d.withCache(cacheKey, unpacked, func() (string, error) {
		var lastErr error
		for _, c := range candidates {
			var err error
			if c.ftpDir != "" {
				err = d.downloadFTP(c.ftpDir+"/"+c.url, localFile)
			} else {
				err = d.downloadFile(c.url, localFile)
			}
			if err != nil {
				d.logger.Warnf("[%s] Failed to download %s CLK: %v", taskID, c.label, err)
				lastErr = err
				continue
			}
			lastErr = nil
			break
		}
		if lastErr != nil {
			return "", fmt.Errorf("failed to download precise clock: %w", lastErr)
		}

		if err := d.decompressFile(localFile, unpacked); err != nil {
			return "", fmt.Errorf("failed to unpack CLK: %w", err)
		}

		d.logger.Infof("[%s] Downloaded precise clock: %s", taskID, unpacked)
		os.Remove(localFile)
		return unpacked, nil
	})
}

type precisePairCandidate struct {
	label   string
	sp3Dir  string
	sp3Name string
	clkDir  string
	clkName string
	sp3URL  string
	clkURL  string
}

// DownloadPreciseOrbitClock downloads a matched SP3/CLK pair from the same
// analysis center/product series. Mixing the first available orbit from one
// center with the first available clock from another can leave a systematic PPP
// coordinate bias while the FIX percentage barely changes.
func (d *FileDownloader) DownloadPreciseOrbitClock(date time.Time, taskID string) (string, string, error) {
	sp3, clk, _, err := d.downloadPreciseOrbitClock(date, taskID)
	return sp3, clk, err
}

func (d *FileDownloader) downloadPreciseOrbitClock(date time.Time, taskID string) (string, string, string, error) {
	week, dow := getGPSWeekAndDOW(date)
	year, doy := getYearDay(date)

	cacheDir, err := d.cacheDateDir(date)
	if err != nil {
		return "", "", "", fmt.Errorf("cache dir: %w", err)
	}

	sp3Out := filepath.Join(cacheDir, "paired.sp3")
	clkOut := filepath.Join(cacheDir, "paired.clk")
	cacheKey := "sp3clk_" + date.Format("20060102")
	sp3Download := filepath.Join(cacheDir, "paired.sp3.download")
	clkDownload := filepath.Join(cacheDir, "paired.clk.download")

	ftpWeekDir := fmt.Sprintf("/gnss/products/%d", week)
	candidates := []precisePairCandidate{
		{
			label:   "CDDIS_COD_FINAL",
			sp3Dir:  ftpWeekDir,
			sp3Name: fmt.Sprintf("COD0OPSFIN_%d%03d0000_01D_05M_ORB.SP3.gz", year, doy),
			clkDir:  ftpWeekDir,
			clkName: fmt.Sprintf("COD0OPSFIN_%d%03d0000_01D_30S_CLK.CLK.gz", year, doy),
		},
		{
			label:   "CDDIS_COD_RAPID",
			sp3Dir:  ftpWeekDir,
			sp3Name: fmt.Sprintf("COD0OPSRAP_%d%03d0000_01D_05M_ORB.SP3.gz", year, doy),
			clkDir:  ftpWeekDir,
			clkName: fmt.Sprintf("COD0OPSRAP_%d%03d0000_01D_05M_CLK.CLK.gz", year, doy),
		},
		{
			label:   "CDDIS_IGS_FINAL",
			sp3Dir:  ftpWeekDir,
			sp3Name: fmt.Sprintf("IGS0OPSFIN_%d%03d0000_01D_15M_ORB.SP3.gz", year, doy),
			clkDir:  ftpWeekDir,
			clkName: fmt.Sprintf("IGS0OPSFIN_%d%03d0000_01D_30S_CLK.CLK.gz", year, doy),
		},
		{
			label:   "CDDIS_IGS_RAPID",
			sp3Dir:  ftpWeekDir,
			sp3Name: fmt.Sprintf("IGS0OPSRAP_%d%03d0000_01D_15M_ORB.SP3.gz", year, doy),
			clkDir:  ftpWeekDir,
			clkName: fmt.Sprintf("IGS0OPSRAP_%d%03d0000_01D_05M_CLK.CLK.gz", year, doy),
		},
		{
			label:  "BKG_IGS_FINAL",
			sp3URL: fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/IGS0OPSFIN_%d%03d0000_01D_15M_ORB.SP3.gz", week, year, doy),
			clkURL: fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/IGS0OPSFIN_%d%03d0000_01D_30S_CLK.CLK.gz", week, year, doy),
		},
		{
			label:  "BKG_IGS_RAPID",
			sp3URL: fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/IGS0OPSRAP_%d%03d0000_01D_15M_ORB.SP3.gz", week, year, doy),
			clkURL: fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/IGS0OPSRAP_%d%03d0000_01D_05M_CLK.CLK.gz", week, year, doy),
		},
	}

	for _, u := range ultraRapidIssues(date) {
		uDate := time.Date(u.year, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, u.doy-1)
		uWeek, _ := getGPSWeekAndDOW(uDate)
		candidates = append(candidates,
			precisePairCandidate{
				label:   fmt.Sprintf("CDDIS_IGS_ULTRA_%02d", u.hour),
				sp3Dir:  fmt.Sprintf("/gnss/products/%d", uWeek),
				sp3Name: fmt.Sprintf("IGS0OPSULT_%d%03d%02d00_02D_15M_ORB.SP3.gz", u.year, u.doy, u.hour),
				clkDir:  fmt.Sprintf("/gnss/products/%d", uWeek),
				clkName: fmt.Sprintf("IGS0OPSULT_%d%03d%02d00_02D_15M_CLK.CLK.gz", u.year, u.doy, u.hour),
			},
			precisePairCandidate{
				label:  fmt.Sprintf("BKG_IGS_ULTRA_%02d", u.hour),
				sp3URL: fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/IGS0OPSULT_%d%03d%02d00_02D_15M_ORB.SP3.gz", uWeek, u.year, u.doy, u.hour),
				clkURL: fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/IGS0OPSULT_%d%03d%02d00_02D_15M_CLK.CLK.gz", uWeek, u.year, u.doy, u.hour),
			},
			precisePairCandidate{
				label:   fmt.Sprintf("CDDIS_WUM_ULTRA_%02d", u.hour),
				sp3Dir:  fmt.Sprintf("/gnss/products/mgex/%d", uWeek),
				sp3Name: fmt.Sprintf("WUM0MGXULT_%d%03d%02d00_01D_05M_ORB.SP3.gz", u.year, u.doy, u.hour),
				clkDir:  fmt.Sprintf("/gnss/products/mgex/%d", uWeek),
				clkName: fmt.Sprintf("WUM0MGXULT_%d%03d%02d00_01D_05M_CLK.CLK.gz", u.year, u.doy, u.hour),
			},
			precisePairCandidate{
				label:   fmt.Sprintf("CDDIS_GFZ_ULTRA_%02d", u.hour),
				sp3Dir:  fmt.Sprintf("/gnss/products/%d", uWeek),
				sp3Name: fmt.Sprintf("GFZ0OPSULT_%d%03d%02d00_02D_05M_ORB.SP3.gz", u.year, u.doy, u.hour),
				clkDir:  fmt.Sprintf("/gnss/products/%d", uWeek),
				clkName: fmt.Sprintf("GFZ0OPSULT_%d%03d%02d00_02D_05M_CLK.CLK.gz", u.year, u.doy, u.hour),
			},
		)
	}

	candidates = append(candidates, []precisePairCandidate{
		{
			label:  "AIUB_CODE_MGEX_FINAL",
			sp3URL: fmt.Sprintf("http://ftp.aiub.unibe.ch/CODE_MGEX/CODE/%d/COD0MGXFIN_%d%03d0000_01D_05M_ORB.SP3.gz", year, year, doy),
			clkURL: fmt.Sprintf("http://ftp.aiub.unibe.ch/CODE_MGEX/CODE/%d/COD0MGXFIN_%d%03d0000_01D_30S_CLK.CLK.gz", year, year, doy),
		},
		{
			label:  "AIUB_CODE_MGEX_RAPID",
			sp3URL: fmt.Sprintf("http://ftp.aiub.unibe.ch/CODE_MGEX/CODE/%d/COD0MGXRAP_%d%03d0000_01D_05M_ORB.SP3.gz", year, year, doy),
			clkURL: fmt.Sprintf("http://ftp.aiub.unibe.ch/CODE_MGEX/CODE/%d/COD0MGXRAP_%d%03d0000_01D_30S_CLK.CLK.gz", year, year, doy),
		},
		{
			label:   "CDDIS_OLD_FINAL",
			sp3Dir:  ftpWeekDir,
			sp3Name: fmt.Sprintf("igs%d%d.sp3.Z", week, dow),
			clkDir:  ftpWeekDir,
			clkName: fmt.Sprintf("igs%d%d.clk_30s.Z", week, dow),
		},
		{
			label:   "CDDIS_OLD_RAPID",
			sp3Dir:  ftpWeekDir,
			sp3Name: fmt.Sprintf("igr%d%d.sp3.Z", week, dow),
			clkDir:  ftpWeekDir,
			clkName: fmt.Sprintf("igr%d%d.clk.Z", week, dow),
		},
		{
			label:  "BKG_OLD_FINAL",
			sp3URL: fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/igs%d%d.sp3.gz", week, week, dow),
			clkURL: fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/igs%d%d.clk.gz", week, week, dow),
		},
		{
			label:  "BKG_OLD_RAPID",
			sp3URL: fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/igr%d%d.sp3.gz", week, week, dow),
			clkURL: fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/igr%d%d.clk.gz", week, week, dow),
		},
	}...)

	lock := d.lockFor(cacheKey)
	lock.Lock()
	defer lock.Unlock()

	if sp3Info, sp3Err := os.Stat(sp3Out); sp3Err == nil && sp3Info.Size() > 0 {
		if clkInfo, clkErr := os.Stat(clkOut); clkErr == nil && clkInfo.Size() > 0 {
			d.logger.Infof("[cache hit] %s: %s + %s", cacheKey, sp3Out, clkOut)
			source, _ := os.ReadFile(filepath.Join(cacheDir, "paired.source"))
			return sp3Out, clkOut, strings.TrimSpace(string(source)), nil
		}
	}

	var lastErr error
	for _, c := range candidates {
		_ = os.Remove(filepath.Join(cacheDir, "paired.source"))
		os.Remove(sp3Download)
		os.Remove(clkDownload)
		os.Remove(sp3Out)
		os.Remove(clkOut)

		if err := d.downloadPrecisePairFile(c.sp3Dir, c.sp3Name, c.sp3URL, sp3Download); err != nil {
			d.logger.Warnf("[%s] Failed to download %s SP3 pair member: %v", taskID, c.label, err)
			lastErr = err
			continue
		}
		if err := d.downloadPrecisePairFile(c.clkDir, c.clkName, c.clkURL, clkDownload); err != nil {
			d.logger.Warnf("[%s] Failed to download %s CLK pair member: %v", taskID, c.label, err)
			lastErr = err
			continue
		}
		if err := d.decompressFile(sp3Download, sp3Out); err != nil {
			lastErr = fmt.Errorf("failed to unpack paired SP3: %w", err)
			d.logger.Warnf("[%s] %s", taskID, lastErr)
			continue
		}
		if err := d.decompressFile(clkDownload, clkOut); err != nil {
			lastErr = fmt.Errorf("failed to unpack paired CLK: %w", err)
			d.logger.Warnf("[%s] %s", taskID, lastErr)
			continue
		}

		os.Remove(sp3Download)
		os.Remove(clkDownload)
		d.logger.Infof("[%s] Downloaded matched precise products %s: %s + %s", taskID, c.label, sp3Out, clkOut)
		if err := os.WriteFile(filepath.Join(cacheDir, "paired.source"), []byte(c.label), 0644); err != nil {
			d.logger.Warnf("Product source metadata: %v", err)
		}
		return sp3Out, clkOut, c.label, nil
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("no precise product candidates")
	}
	return "", "", "", fmt.Errorf("failed to download matched precise orbit/clock pair: %w", lastErr)
}

func (d *FileDownloader) downloadPrecisePairFile(ftpDir, name, url, destPath string) error {
	if ftpDir != "" {
		return d.downloadFTP(ftpDir+"/"+name, destPath)
	}
	return d.downloadFile(url, destPath)
}

// PPPProductSet — согласованный набор точных продуктов одного центра анализа.
// Для PPP-AR нельзя независимо выбирать SP3, CLK и BIA у разных центров:
// часы и OSB/phase-bias должны соответствовать одной и той же системе отсчёта.
type PPPProductSet struct {
	Source        string
	Series        string
	EphemerisFile string
	ClockFile     string
	ERPFile       string
	BIAFile       string
	AttitudeFile  string
}

type cnesProductCandidate struct {
	label   string
	dir     string
	sp3Name string
	clkName string
	erpName string
	biaName string
	attName string
}

// DownloadCNESPPPProducts скачивает финальный комплект GRG0MGXFIN
// для PPP/PPP-AR: SP3 + CLK + BIA + ATT и, если доступен, ERP.
//
// ВАЖНО:
//   - для PPP-AR используется согласованная серия GRG0MGXFIN;
//   - орбиты, часы и OSB берутся из GRG0MGXFIN;
//   - ERP, если доступен, берётся из недельного GRG0OPSFIN того же центра;
//   - недостающие продукты не добираются у CODE/IGS/GFZ/CAS;
//   - CDDIS хранит GRG products в обычном каталоге GPS-недели
//     /gnss/products/WWWW/;
//   - отдельные имена grg_fin_* исключают использование старого RAP/смешанного
//     кэша после изменения логики загрузки.
func (d *FileDownloader) DownloadCNESPPPProducts(date time.Time, taskID string, requireBIA bool) (*PPPProductSet, error) {
	week, dow := getGPSWeekAndDOW(date)
	year, doy := getYearDay(date)
	weekStartYear, weekStartDOY := getYearDay(date.UTC().AddDate(0, 0, -dow))

	cacheDir, err := d.cacheDateDir(date)
	if err != nil {
		return nil, fmt.Errorf("cache dir: %w", err)
	}

	sp3Out := filepath.Join(cacheDir, "grg_fin_sp3.sp3")
	clkOut := filepath.Join(cacheDir, "grg_fin_clk.clk")
	erpOut := filepath.Join(cacheDir, "grg_fin_erp.erp")
	biaOut := filepath.Join(cacheDir, "grg_fin_bia.bia")
	attOut := filepath.Join(cacheDir, "grg_fin_att.obx")
	cacheKey := "ppp_grg_fin_" + date.Format("20060102")

	// CDDIS: обычный недельный каталог. Никакого /products/mgex/ здесь нет.
	weekDir := fmt.Sprintf("/gnss/products/%d", week)
	c := cnesProductCandidate{
		label:   "GRG0MGXFIN",
		dir:     weekDir,
		sp3Name: fmt.Sprintf("GRG0MGXFIN_%d%03d0000_01D_05M_ORB.SP3.gz", year, doy),
		clkName: fmt.Sprintf("GRG0MGXFIN_%d%03d0000_01D_30S_CLK.CLK.gz", year, doy),
		erpName: fmt.Sprintf("GRG0OPSFIN_%d%03d0000_07D_01D_ERP.ERP.gz", weekStartYear, weekStartDOY),
		biaName: fmt.Sprintf("GRG0MGXFIN_%d%03d0000_01D_01D_OSB.BIA.gz", year, doy),
		attName: fmt.Sprintf("GRG0MGXFIN_%d%03d0000_01D_30S_ATT.OBX.gz", year, doy),
	}

	lock := d.lockFor(cacheKey)
	lock.Lock()
	defer lock.Unlock()

	if nonEmptyFile(sp3Out) && nonEmptyFile(clkOut) && nonEmptyFile(attOut) && (!requireBIA || nonEmptyFile(biaOut)) {
		d.logger.Infof("[cache hit] %s: GRG0MGXFIN SP3/CLK/BIA/ATT", cacheKey)
		return &PPPProductSet{
			Source:        "GRG",
			Series:        "GRG0MGXFIN",
			EphemerisFile: sp3Out,
			ClockFile:     clkOut,
			ERPFile:       existingFileOrEmpty(erpOut),
			BIAFile:       existingFileOrEmpty(biaOut),
			AttitudeFile:  attOut,
		}, nil
	}

	sp3Download := filepath.Join(cacheDir, "grg_fin_sp3.download")
	clkDownload := filepath.Join(cacheDir, "grg_fin_clk.download")
	erpDownload := filepath.Join(cacheDir, "grg_fin_erp.download")
	biaDownload := filepath.Join(cacheDir, "grg_fin_bia.download")
	attDownload := filepath.Join(cacheDir, "grg_fin_att.download")

	// Не оставляем частично скачанный комплект от предыдущей неудачной попытки.
	for _, p := range []string{
		sp3Download, clkDownload, erpDownload, biaDownload, attDownload,
		sp3Out, clkOut, erpOut, biaOut, attOut,
	} {
		_ = os.Remove(p)
	}

	if err := d.downloadCNESProductFile(c, c.sp3Name, sp3Download); err != nil {
		return nil, d.cleanupCNESAttempt(
			fmt.Errorf("%s SP3: %w", c.label, err),
			sp3Download, clkDownload, erpDownload, biaDownload, attDownload,
			sp3Out, clkOut, erpOut, biaOut, attOut,
		)
	}

	if err := d.downloadCNESProductFile(c, c.attName, attDownload); err != nil {
		return nil, d.cleanupCNESAttempt(fmt.Errorf("%s ATT: %w", c.label, err),
			sp3Download, clkDownload, erpDownload, biaDownload, attDownload, sp3Out, clkOut, erpOut, biaOut, attOut)
	}

	if err := d.downloadCNESProductFile(c, c.clkName, clkDownload); err != nil {
		return nil, d.cleanupCNESAttempt(
			fmt.Errorf("%s CLK: %w", c.label, err),
			sp3Download, clkDownload, erpDownload, biaDownload, attDownload,
			sp3Out, clkOut, erpOut, biaOut, attOut,
		)
	}

	biaAvailable := true
	if err := d.downloadCNESProductFile(c, c.biaName, biaDownload); err != nil {
		biaAvailable = false
		if requireBIA {
			return nil, d.cleanupCNESAttempt(
				fmt.Errorf("%s BIA: %w", c.label, err),
				sp3Download, clkDownload, erpDownload, biaDownload, attDownload,
				sp3Out, clkOut, erpOut, biaOut, attOut,
			)
		}
		d.logger.Warnf("[%s] %s BIA unavailable; float PPP will continue without AR bias: %v", taskID, c.label, err)
	}

	if err := d.decompressFile(sp3Download, sp3Out); err != nil {
		return nil, d.cleanupCNESAttempt(
			fmt.Errorf("%s unpack SP3: %w", c.label, err),
			sp3Download, clkDownload, erpDownload, biaDownload, attDownload,
			sp3Out, clkOut, erpOut, biaOut, attOut,
		)
	}
	if err := d.decompressFile(attDownload, attOut); err != nil {
		return nil, d.cleanupCNESAttempt(fmt.Errorf("%s unpack ATT: %w", c.label, err),
			sp3Download, clkDownload, erpDownload, biaDownload, attDownload,
			sp3Out, clkOut, erpOut, biaOut, attOut)
	}
	if err := d.decompressFile(clkDownload, clkOut); err != nil {
		return nil, d.cleanupCNESAttempt(
			fmt.Errorf("%s unpack CLK: %w", c.label, err),
			sp3Download, clkDownload, erpDownload, biaDownload, attDownload,
			sp3Out, clkOut, erpOut, biaOut, attOut,
		)
	}

	biaFile := ""
	if biaAvailable {
		if err := d.decompressFile(biaDownload, biaOut); err != nil {
			if requireBIA {
				return nil, d.cleanupCNESAttempt(
					fmt.Errorf("%s unpack BIA: %w", c.label, err),
					sp3Download, clkDownload, erpDownload, biaDownload, attDownload,
					sp3Out, clkOut, erpOut, biaOut, attOut,
				)
			}
			d.logger.Warnf("[%s] %s BIA unpack failed; float PPP will continue: %v", taskID, c.label, err)
			_ = os.Remove(biaOut)
		} else {
			biaFile = biaOut
		}
	}

	// ERP необязателен для завершения загрузки. Если CNES/CLS GRG ERP отсутствует,
	// другой центр не подмешиваем.
	erpFile := ""
	if err := d.downloadCNESProductFile(c, c.erpName, erpDownload); err != nil {
		d.logger.Warnf("[%s] %s ERP unavailable; continuing without ERP: %v", taskID, c.label, err)
	} else if err := d.decompressFile(erpDownload, erpOut); err != nil {
		d.logger.Warnf("[%s] %s ERP unpack failed; continuing without ERP: %v", taskID, c.label, err)
		_ = os.Remove(erpOut)
	} else {
		erpFile = erpOut
	}

	for _, p := range []string{sp3Download, clkDownload, erpDownload, biaDownload, attDownload} {
		_ = os.Remove(p)
	}

	d.logger.Infof(
		"[%s] Downloaded GRG0MGXFIN product set: SP3=%s CLK=%s ERP=%s BIA=%s ATT=%s",
		taskID, sp3Out, clkOut, erpFile, biaFile, attOut,
	)

	return &PPPProductSet{
		Source:        "GRG",
		Series:        "GRG0MGXFIN",
		EphemerisFile: sp3Out,
		ClockFile:     clkOut,
		ERPFile:       erpFile,
		BIAFile:       biaFile,
		AttitudeFile:  attOut,
	}, nil
}

// downloadCNESProductFile скачивает продукт GRG из каталога GPS-недели CDDIS.
func (d *FileDownloader) downloadCNESProductFile(c cnesProductCandidate, name, destPath string) error {
	remotePath := strings.TrimRight(c.dir, "/") + "/" + name
	return d.downloadFTP(remotePath, destPath)
}

// cleanupCNESAttempt удаляет частично сформированный комплект и возвращает ошибку.
func (d *FileDownloader) cleanupCNESAttempt(err error, paths ...string) error {
	for _, p := range paths {
		_ = os.Remove(p)
	}
	return fmt.Errorf("failed to download a complete GRG0MGXFIN PPP product set: %w", err)
}

func nonEmptyFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Size() > 0
}

func existingFileOrEmpty(path string) string {
	if nonEmptyFile(path) {
		return path
	}
	return ""
}

// DownloadERP скачивает параметры вращения Земли (ERP).
// Новый формат (IGS3, после ~2022): файлы индексируются по DOY воскресенья
// GPS-недели (не дня наблюдения!). Воскресенье может быть в другом году.
// Старый формат (до ~2022): COD{WWWW}{D}.ERP.Z на AIUB (HTTP, без авторизации).
func (d *FileDownloader) DownloadERP(date time.Time, taskID string) (string, error) {
	week, dow := getGPSWeekAndDOW(date)
	sunYear, sunDOY := getWeekSunday(date)

	cacheDir, err := d.cacheDateDir(date)
	if err != nil {
		return "", fmt.Errorf("cache dir: %w", err)
	}
	unpacked := filepath.Join(cacheDir, "erp.erp")
	cacheKey := "erp_" + date.Format("20060102")
	localFile := filepath.Join(cacheDir, "erp.download")

	ftpWeekDir := fmt.Sprintf("/gnss/products/%d", week)

	type erpCandidate struct {
		label  string
		ftpDir string
		url    string
	}

	year, doy := getYearDay(date)

	candidates := []erpCandidate{
		// ── AIUB CODE MGEX FINAL: суточные, DOY наблюдения — самый надёжный ──
		{"AIUB_COD_MGEX_FINAL", "",
			fmt.Sprintf("http://ftp.aiub.unibe.ch/CODE_MGEX/CODE/%d/COD0MGXFIN_%d%03d0000_01D_12H_ERP.ERP.gz",
				year, year, doy)},
		// ── BKG IGS FINAL: недельный, DOY воскресенья ────────────────────────
		{"BKG_IGS_FINAL", "",
			fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/IGS0OPSFIN_%d%03d0000_07D_01D_ERP.ERP.gz",
				week, sunYear, sunDOY)},
		{"CDDIS_IGS_FINAL", ftpWeekDir,
			fmt.Sprintf("IGS0OPSFIN_%d%03d0000_07D_01D_ERP.ERP.gz", sunYear, sunDOY)},
		// ── BKG IGS RAPID: суточные, DOY наблюдения ──────────────────────────
		{"BKG_IGS_RAPID", "",
			fmt.Sprintf("https://igs.bkg.bund.de/root_ftp/IGS/products/%d/IGS0OPSRAP_%d%03d0000_01D_01D_ERP.ERP.gz",
				week, year, doy)},
		{"CDDIS_IGS_RAPID", ftpWeekDir,
			fmt.Sprintf("IGS0OPSRAP_%d%03d0000_01D_01D_ERP.ERP.gz", year, doy)},
		// ── Старый формат (до ~2022): COD{WWWW}{D}.ERP.Z на AIUB ─────────────
		{"AIUB_COD_OLD", "",
			fmt.Sprintf("http://ftp.aiub.unibe.ch/CODE/%d/COD%d%d.ERP.Z",
				date.Year(), week, dow)},
	}

	return d.withCache(cacheKey, unpacked, func() (string, error) {
		var lastErr error
		for _, c := range candidates {
			var err error
			if c.ftpDir != "" {
				err = d.downloadFTP(c.ftpDir+"/"+c.url, localFile)
			} else {
				err = d.downloadFile(c.url, localFile)
			}
			if err != nil {
				d.logger.Warnf("[%s] Failed to download %s ERP: %v", taskID, c.label, err)
				lastErr = err
				continue
			}
			lastErr = nil
			break
		}
		if lastErr != nil {
			return "", fmt.Errorf("failed to download ERP: %w", lastErr)
		}

		if err := d.decompressFile(localFile, unpacked); err != nil {
			return "", fmt.Errorf("failed to unpack ERP: %w", err)
		}

		d.logger.Infof("[%s] Downloaded ERP: %s", taskID, unpacked)
		os.Remove(localFile)
		return unpacked, nil
	})
}

// DownloadDCB скачивает Differential Code Bias.
// Новый формат (после ~2020): CAS0OPSRAP_YYYYDDD..._DCB.BIA.gz на BKG
// в папке /root_ftp/IGS/products/{week}/ — без авторизации.
// Старый формат (до ~2020): COM{WWWW}{D}.DCB.Z на AIUB — по GPS-неделе и DOW.
func (d *FileDownloader) DownloadDCB(date time.Time, taskID string) (string, error) {
	year, doy := getYearDay(date)

	cacheDir, err := d.cacheDateDir(date)
	if err != nil {
		return "", fmt.Errorf("cache dir: %w", err)
	}
	outFile := filepath.Join(cacheDir, "dcb.bsx")
	cacheKey := "dcb_" + date.Format("20060102")
	gzFile := filepath.Join(cacheDir, "dcb.bsx.gz")

	ftpDir := fmt.Sprintf("/gnss/products/bias/%d", year)

	type candidate struct {
		label   string
		ftpPath string
		httpURL string
	}

	candidates := []candidate{
		{"CDDIS_CAS",
			ftpDir + fmt.Sprintf("/CAS0OPSRAP_%d%03d0000_01D_01D_DCB.BIA.gz", year, doy),
			""},
		{"CDDIS_CODE",
			ftpDir + fmt.Sprintf("/COD0OPSFIN_%d%03d0000_01D_01D_DCB.BIA.gz", year, doy),
			""},
		{"CAS_HTTP",
			"",
			fmt.Sprintf("https://ftp.gipp.org.cn/product/dcb/mgex/%d/CAS0OPSRAP_%d%03d0000_01D_01D_DCB.BIA.gz",
				year, year, doy)},
	}

	return d.withCache(cacheKey, outFile, func() (string, error) {
		var lastErr error
		for _, c := range candidates {
			var err error
			if c.ftpPath != "" {
				err = d.downloadFTP(c.ftpPath, gzFile)
			} else {
				err = d.downloadFile(c.httpURL, gzFile)
			}
			if err != nil {
				d.logger.Warnf("[%s] Failed to download %s DCB: %v", taskID, c.label, err)
				lastErr = err
				continue
			}
			lastErr = nil
			break
		}
		if lastErr != nil {
			return "", fmt.Errorf("failed to download DCB: %w", lastErr)
		}

		if err := d.gunzipFile(gzFile, outFile); err != nil {
			return "", fmt.Errorf("failed to unpack DCB: %w", err)
		}

		os.Remove(gzFile)
		d.logger.Infof("[%s] Downloaded DCB: %s", taskID, outFile)
		return outFile, nil
	})
}

// DownloadBIA скачивает файл фазовых смещений (BIA/OSB) для PPP-AR.
// Источник: CDDIS FTP (gdc.cddis.eosdis.nasa.gov:21, anonymous).
func (d *FileDownloader) DownloadBIA(date time.Time, taskID string) (string, error) {
	week, _ := getGPSWeekAndDOW(date)
	year, doy := getYearDay(date)

	cacheDir, err := d.cacheDateDir(date)
	if err != nil {
		return "", fmt.Errorf("cache dir: %w", err)
	}
	outFile := filepath.Join(cacheDir, "bia.bia")
	cacheKey := "bia_" + date.Format("20060102")
	gzFile := filepath.Join(cacheDir, "bia.bia.gz")

	// Старый универсальный загрузчик BIA оставляем без изменений.
	// Он больше не используется новой строгой WUM-загрузкой, но должен компилироваться.
	mgexDir := fmt.Sprintf("/gnss/products/mgex/%d", week)
	opsDir := fmt.Sprintf("/gnss/products/%d", week)

	type biaCandidate struct {
		label   string
		ftpPath string // если не пусто — FTP CDDIS
		httpURL string
	}

	candidates := []biaCandidate{
		// ── Финальный CODE MGEX (задержка ~2 недели) ──
		{label: "CODE_MGX_FIN",
			ftpPath: fmt.Sprintf("%s/COD0MGXFIN_%d%03d0000_01D_01D_OSB.BIA.gz", mgexDir, year, doy)},
		// ── Rapid/Ultra источники для PPP-AR день-в-день ──
		// CODE rapid OSB (~1 сутки задержки)
		{label: "CODE_OPS_RAP",
			ftpPath: fmt.Sprintf("%s/COD0OPSRAP_%d%03d0000_01D_01D_OSB.BIA.gz", opsDir, year, doy)},
		{label: "CODE_MGX_RAP",
			ftpPath: fmt.Sprintf("%s/COD0MGXRAP_%d%03d0000_01D_01D_OSB.BIA.gz", mgexDir, year, doy)},
		{label: "AIUB_CODE_RAP",
			httpURL: fmt.Sprintf("http://ftp.aiub.unibe.ch/CODE_MGEX/CODE/%d/COD0MGXRAP_%d%03d0000_01D_01D_OSB.BIA.gz",
				year, year, doy)},
		// CNES/CLS GRG rapid — целевой продукт для PPP-AR (integer WL/NL biases)
		{label: "GRG_RAP",
			ftpPath: fmt.Sprintf("%s/GRG0MGXRAP_%d%03d0000_01D_01D_OSB.BIA.gz", mgexDir, year, doy)},
	}

	// WUM (Wuhan) Ultra BIA — свежайшие фазовые смещения, публикуются вместе
	// с WUM Ultra SP3/CLK, поддерживают PPP-AR по multi-GNSS.
	for _, u := range ultraRapidIssues(date) {
		uWeek, _ := getGPSWeekAndDOW(time.Date(u.year, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, u.doy-1))
		candidates = append(candidates, biaCandidate{
			label: fmt.Sprintf("WUM_ULTRA_%02d", u.hour),
			ftpPath: fmt.Sprintf("/gnss/products/mgex/%d/WUM0MGXULT_%d%03d%02d00_01D_01D_OSB.BIA.gz",
				uWeek, u.year, u.doy, u.hour),
		})
	}

	return d.withCache(cacheKey, outFile, func() (string, error) {
		var lastErr error
		for _, c := range candidates {
			var err error
			if c.ftpPath != "" {
				err = d.downloadFTP(c.ftpPath, gzFile)
			} else {
				err = d.downloadFile(c.httpURL, gzFile)
			}
			if err != nil {
				d.logger.Warnf("[%s] Failed to download %s BIA: %v", taskID, c.label, err)
				lastErr = err
				continue
			}
			lastErr = nil
			break
		}
		if lastErr != nil {
			return "", fmt.Errorf("failed to download BIA: %w", lastErr)
		}

		if err := d.gunzipFile(gzFile, outFile); err != nil {
			return "", fmt.Errorf("failed to unpack BIA: %w", err)
		}

		os.Remove(gzFile)
		d.logger.Infof("[%s] Downloaded BIA: %s", taskID, outFile)
		return outFile, nil
	})
}

// downloadFile скачивает файл по URL.
// Проверяет Content-Type — CDDIS без авторизации возвращает text/html при HTTP 200.
func (d *FileDownloader) downloadFile(url, destPath string) error {
	d.logger.Infof("Downloading: %s", url)

	resp, err := d.client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, url)
	}

	contentType := resp.Header.Get("Content-Type")
	if strings.Contains(contentType, "text/html") {
		return fmt.Errorf("server returned HTML (auth required?): %s", url)
	}

	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}

	out, err := os.Create(destPath)
	if err != nil {
		return err
	}
	defer out.Close()

	written, err := io.Copy(out, resp.Body)
	if err != nil {
		return err
	}

	if written == 0 {
		os.Remove(destPath)
		return fmt.Errorf("empty response from: %s", url)
	}

	d.logger.Infof("Downloaded %s (%d bytes)", destPath, written)
	return nil
}

// gunzipFile распаковывает gzip файл.
// При невалидном gzip (например HTML вместо архива) удаляет исходный файл.
func (d *FileDownloader) gunzipFile(src, dst string) error {
	reader, err := os.Open(src)
	if err != nil {
		return err
	}
	defer reader.Close()

	gzReader, err := gzip.NewReader(reader)
	if err != nil {
		os.Remove(src)
		return fmt.Errorf("not a valid gzip %s: %w", src, err)
	}
	defer gzReader.Close()

	writer, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer writer.Close()

	_, err = io.Copy(writer, gzReader)
	if err != nil {
		return err
	}

	d.logger.Infof("Unpacked: %s -> %s", src, dst)
	return nil
}

// uncompressZ распаковывает файл в формате Unix compress (.Z) через системный uncompress/gunzip.
// Используется для старых продуктов IGS (DCB до ~2018).
func (d *FileDownloader) uncompressZ(src, dst string) error {
	// Пробуем uncompress (стандартный инструмент Unix compress)
	cmd := exec.Command("uncompress", "-c", src)
	out, err := cmd.Output()
	if err != nil {
		// Fallback: некоторые системы распаковывают .Z через gzip -d
		cmd2 := exec.Command("gzip", "-dc", src)
		out, err = cmd2.Output()
		if err != nil {
			return fmt.Errorf("cannot decompress .Z file %s: %w", src, err)
		}
	}
	if err := os.WriteFile(dst, out, 0644); err != nil {
		return fmt.Errorf("write decompressed DCB: %w", err)
	}
	d.logger.Infof("Unpacked .Z: %s -> %s (%d bytes)", src, dst, len(out))
	return nil
}

// decompressFile автоматически определяет формат сжатия по магическим байтам
// и распаковывает файл: 0x1f 0x8b → gzip, 0x1f 0x9d → Unix compress (.Z).
func (d *FileDownloader) decompressFile(src, dst string) error {
	f, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open for magic detection %s: %w", src, err)
	}
	magic := make([]byte, 2)
	_, err = f.Read(magic)
	f.Close()
	if err != nil {
		return fmt.Errorf("read magic bytes %s: %w", src, err)
	}

	switch {
	case magic[0] == 0x1f && magic[1] == 0x8b:
		return d.gunzipFile(src, dst)
	case magic[0] == 0x1f && magic[1] == 0x9d:
		return d.uncompressZ(src, dst)
	default:
		return fmt.Errorf("unknown compression format (magic %02x %02x) for %s", magic[0], magic[1], src)
	}
}

// DownloadBaseStation скачивает наблюдения с базовой станции
// Автоматически конвертирует CRX в RINEX если необходимо
func (d *FileDownloader) DownloadBaseStation(stationID string, date time.Time, taskID string, converter *ConverterService) (string, error) {
	year, doy := getYearDay(date)
	stationID = strings.ToUpper(stationID)

	// Пробуем RINEX 2.x формат .o
	urlRinex2 := fmt.Sprintf("https://cddis.nasa.gov/archive/gnss/data/daily/%d/%03d/%s%03d0.%02do.gz",
		year, doy, strings.ToLower(stationID), doy, year%100)

	// Пробуем Hatanaka сжатый формат .crx
	urlCrx := fmt.Sprintf("https://cddis.nasa.gov/archive/gnss/data/daily/%d/%03d/%s%03d0.%02dcrx.gz",
		year, doy, strings.ToLower(stationID), doy, year%100)

	// Суточный файл базовой станции одинаков для всех задач за этот день —
	// кэшируем по паре (станция, дата).
	cacheDir, err := d.cacheDateDir(date)
	if err != nil {
		return "", fmt.Errorf("cache dir: %w", err)
	}
	filename := filepath.Join(cacheDir, "base_"+strings.ToLower(stationID))
	cacheKey := fmt.Sprintf("base_%s_%s", strings.ToLower(stationID), date.Format("20060102"))
	rnxFile := filename + ".obs"

	return d.withCache(cacheKey, rnxFile, func() (string, error) {
		gzFile := filename + ".gz"

		// Сначала пробуем скачать .crx.gz
		if err := d.downloadFile(urlCrx, gzFile); err == nil {
			d.logger.Infof("[%s] Downloaded CRX file: %s", taskID, gzFile)

			crxFile := filename + ".crx"
			if err := d.gunzipFile(gzFile, crxFile); err != nil {
				return "", err
			}
			os.Remove(gzFile)

			if converter != nil {
				if err := converter.ConvertCRX2RNX(crxFile, rnxFile); err != nil {
					d.logger.Warnf("[%s] CRX conversion failed: %v, trying RINEX2 fallback", taskID, err)
					os.Remove(crxFile)
					return d.downloadBaseStationRinex2(urlRinex2, filename, taskID)
				}
			}
			os.Remove(crxFile)
			d.logger.Infof("[%s] Converted to RINEX: %s", taskID, rnxFile)
			return rnxFile, nil
		}

		// Fallback на RINEX 2.x
		return d.downloadBaseStationRinex2(urlRinex2, filename, taskID)
	})
}

func (d *FileDownloader) downloadBaseStationRinex2(url, filename, taskID string) (string, error) {
	gzFile := filename + ".gz"

	if err := d.downloadFile(url, gzFile); err != nil {
		return "", fmt.Errorf("failed to download base station data: %w", err)
	}

	unpacked := filename + ".obs"
	if err := d.gunzipFile(gzFile, unpacked); err != nil {
		return "", err
	}
	os.Remove(gzFile)

	d.logger.Infof("[%s] Downloaded base station RINEX: %s", taskID, unpacked)
	return unpacked, nil
}
