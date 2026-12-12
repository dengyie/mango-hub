package dbcore

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dengyie/mangohub/hub/cmd/flags"
	"github.com/dengyie/mangohub/hub/database/models"
	"github.com/dengyie/mangohub/hub/internal/config"
	"github.com/dengyie/mangohub/hub/internal/migrations"
	"github.com/dengyie/mangohub/hub/internal/sqlitetune"
	logger "github.com/dengyie/mangohub/hub/utils/log"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// zipDirectoryExcluding 将 srcDir 打包为 dstZip，exclude 是绝对路径集合需要排除。
// 归档先写入同目录临时文件，完整关闭 zip/file 后再原子 rename，避免留下
// 一个看似可用但实际截断的升级/恢复归档。
func zipDirectoryExcluding(srcDir, dstZip string, exclude map[string]struct{}) error {
	normExclude := make(map[string]struct{}, len(exclude))
	for p := range exclude {
		abs, err := filepath.Abs(p)
		if err != nil {
			return err
		}
		normExclude[abs] = struct{}{}
	}

	tmp, err := os.CreateTemp(filepath.Dir(dstZip), ".backup-*.zip.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	removeTmp := true
	defer func() {
		_ = tmp.Close()
		if removeTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	zw := zip.NewWriter(tmp)
	absSrc, err := filepath.Abs(srcDir)
	if err != nil {
		_ = zw.Close()
		return err
	}
	walkErr := filepath.Walk(absSrc, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if _, ok := normExclude[path]; ok {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(absSrc, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		zipName := filepath.ToSlash(rel)
		if info.IsDir() {
			_, err := zw.Create(zipName + "/")
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("refusing to archive non-regular file %s", path)
		}
		fh, err := os.Open(path)
		if err != nil {
			return err
		}
		w, err := zw.Create(zipName)
		if err == nil {
			_, err = io.Copy(w, fh)
		}
		closeErr := fh.Close()
		if err != nil {
			return err
		}
		return closeErr
	})
	if err := zw.Close(); err != nil && walkErr == nil {
		walkErr = err
	}
	if err := tmp.Close(); err != nil && walkErr == nil {
		walkErr = err
	}
	if walkErr != nil {
		return walkErr
	}
	if err := os.Rename(tmpPath, dstZip); err != nil {
		return err
	}
	removeTmp = false
	return nil
}

// removeAllInDirExcept 删除 dir 下除 exclude 指定绝对路径外的所有文件和文件夹
func removeAllInDirExcept(dir string, exclude map[string]struct{}) error {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	normExclude := make(map[string]struct{}, len(exclude))
	for p := range exclude {
		abs, _ := filepath.Abs(p)
		normExclude[abs] = struct{}{}
	}
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		full := filepath.Join(absDir, e.Name())
		if _, ok := normExclude[full]; ok {
			continue
		}
		if err := os.RemoveAll(full); err != nil {
			return err
		}
	}
	return nil
}

// unzipToDir 将 zipPath 解压到 dstDir，包含路径遍历保护
func unzipToDir(zipPath, dstDir string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()

	if err := os.MkdirAll(dstDir, 0755); err != nil {
		return err
	}
	absDst, _ := filepath.Abs(dstDir)

	for _, f := range zr.File {
		// 构造目标路径并做路径遍历保护
		cleanName := filepath.Clean(f.Name)
		targetPath := filepath.Join(absDst, cleanName)
		if !strings.HasPrefix(targetPath, absDst+string(os.PathSeparator)) && targetPath != absDst {
			return fmt.Errorf("illegal file path in zip: %s", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(targetPath, 0755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.Create(targetPath)
		if err != nil {
			rc.Close()
			return err
		}
		if _, err := io.Copy(out, rc); err != nil {
			out.Close()
			rc.Close()
			return err
		}
		out.Close()
		rc.Close()
	}
	return nil
}

var (
	instance *gorm.DB
	once     sync.Once
	initErr  error
)

// SystemVersionKey 是记录“上次启动所用版本标识”的配置键（存于 configs 表）。
// 取代旧的 ./data/.komari-version 文件：版本标识随配置库一起备份/恢复，
// 也避免额外的裸文件依赖。
const SystemVersionKey = "system_version"

const (
	mainSQLiteBusyTimeout       = 5 * time.Second
	mainSQLiteCacheSizeKB       = 8 * 1024
	mainSQLiteWALAutoCheckpoint = 256
	mainSQLiteJournalSizeLimit  = 1 << 20
)

// versionID 是当前构建的版本标识，由 SetVersionID 在 Initialize 前注入。
var versionID string

// dbFileExistedAtStartup 记录本次进程启动、打开数据库之前 komari.db 是否已存在，
// 用于区分“全新安装”与“从旧版升级（无版本标记）”。在 doInitialize 打开数据库
// 之前采集。
var dbFileExistedAtStartup bool

// SetVersionID 设置当前构建的版本标识（通常为 CurrentVersion+"-"+VersionHash），
// 用于版本升级检测与自动备份。应在 Initialize() 之前调用；为空则跳过升级备份。
func SetVersionID(id string) {
	versionID = id
}

// ResolveDatabaseFile 返回当前使用的 SQLite 数据库文件路径。
// 优先使用 ./data/mangohub.db；若存在旧版 ./data/komari.db 且 mangohub.db 尚未建立（或为 0 字节空文件），则自动平滑兼容。
func ResolveDatabaseFile() string {
	return resolveDatabaseFileWithPaths(flags.DatabaseFile, "./data/mangohub.db", "./data/komari.db")
}

func resolveDatabaseFileWithPaths(dbFile, mangoPath, komariPath string) string {
	if dbFile == "" || dbFile == "./data/mangohub.db" || dbFile == "./data/komari.db" {
		mangoStat, mangoErr := os.Stat(mangoPath)
		komariStat, komariErr := os.Stat(komariPath)

		// 1. 若 mangohub.db 存在且非空（已有实际业务数据），优先使用
		if mangoErr == nil && mangoStat.Size() > 0 {
			return mangoPath
		}
		// 2. 若存量 komari.db 存在且非空，使用 komari.db 保持向后平滑兼容
		if komariErr == nil && komariStat.Size() > 0 {
			return komariPath
		}
		// 3. 若 mangohub.db 存在（即使刚被创建），且 komari.db 不存在，使用 mangohub.db
		if mangoErr == nil {
			return mangoPath
		}
		// 4. 若 komari.db 存在，使用 komari.db
		if komariErr == nil {
			return komariPath
		}
		// 5. 缺省全新安装
		return mangoPath
	}
	return dbFile
}

// backupOnVersionUpgrade 在检测到版本升级时，把当前 ./data 打包到
// ./data/backup/upgrade-{time}.zip，便于升级（含 metrics 迁移）异常时回滚。
//
// 版本标识存放于配置库（configs 表，键 system_version），因此本函数必须在
// config.SetDb 之后、一次性 metrics 迁移（InitStores）之前调用。
//
// 触发规则：
//   - versionID 为空：跳过（未注入版本，如部分测试场景）。
//   - 配置中无版本且启动前无数据库文件：全新安装，仅写版本，不备份。
//   - 配置中无版本但启动前已有数据库文件：从无版本标记的旧稳定版升级，备份。
//   - 配置中版本与当前不同：版本升级，备份。
//   - 配置中版本与当前一致：无需备份。
//
// 备份失败会阻止本次启动，避免在没有可回滚快照时执行 schema/数据迁移。
func backupOnVersionUpgrade() error {
	if versionID == "" {
		return nil
	}

	prevVersion, readErr := config.GetAs[string](SystemVersionKey)
	prevVersion = strings.TrimSpace(prevVersion)
	versionRecorded := readErr == nil && prevVersion != ""

	if versionRecorded && prevVersion == versionID {
		return nil
	}

	if !versionRecorded && !dbFileExistedAtStartup {
		return writeVersionMarker()
	}

	if instance != nil {
		if err := instance.Exec("PRAGMA wal_checkpoint(TRUNCATE)").Error; err != nil {
			return fmt.Errorf("checkpoint SQLite WAL before backup: %w", err)
		}
	}

	backupDir := filepath.Join(".", "data", "backup")
	if err := os.MkdirAll(backupDir, 0755); err != nil {
		return fmt.Errorf("create backup dir: %w", err)
	}
	tsName := time.Now().UTC().Format("20060102-150405.000")
	bakPath := filepath.Join(backupDir, fmt.Sprintf("upgrade-%s.zip", tsName))
	backupZipPath := filepath.Join(".", "data", "backup.zip")
	themeBackupDir := filepath.Join(".", "data", "theme-backup")
	themeDir := filepath.Join(".", "data", "theme")
	themeReleasesDir := filepath.Join(".", "data", "theme-releases")
	if zipErr := zipDirectoryExcluding("./data", bakPath, map[string]struct{}{
		backupZipPath: {}, backupDir: {}, themeBackupDir: {}, themeDir: {}, themeReleasesDir: {},
	}); zipErr != nil {
		return fmt.Errorf("backup ./data before upgrade (from %q to %q): %w", prevVersion, versionID, zipErr)
	}
	if err := writeBackupManifest(bakPath, prevVersion); err != nil {
		return fmt.Errorf("write backup manifest for %s: %w", bakPath, err)
	}
	logger.Infof("dbcore", "[upgrade-backup] ./data backed up to %s with manifest before upgrade (from %q to %q)", bakPath, prevVersion, versionID)

	if err := pruneUpgradeBackups(backupDir, maxUpgradeBackups); err != nil {
		logger.Errorf("dbcore", "[upgrade-backup] failed to prune old backups: %v", err)
	}
	if err := writeVersionMarker(); err != nil {
		return fmt.Errorf("persist version marker: %w", err)
	}
	return nil
}

type backupManifest struct {
	Version   string `json:"version"`
	Previous  string `json:"previous_version,omitempty"`
	CreatedAt string `json:"created_at"`
	Archive   string `json:"archive"`
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256"`
}

func writeBackupManifest(archivePath string, previousVersion string) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha256.New()
	bytes, err := io.Copy(hash, file)
	if err != nil {
		return err
	}
	manifest := backupManifest{
		Version: versionID, Previous: previousVersion, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Archive: filepath.Base(archivePath), Bytes: bytes, SHA256: hex.EncodeToString(hash.Sum(nil)),
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	manifestPath := archivePath + ".manifest.json"
	tmp, err := os.CreateTemp(filepath.Dir(manifestPath), ".backup-manifest-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, manifestPath)
}

// maxUpgradeBackups 是 data/backup 下 upgrade-*.zip 保留的最大份数。
const maxUpgradeBackups = 3

// maxPreRestoreBackups 是 data/backup 下 pre-restore-*.zip 保留的最大份数。
// 恢复流程会先把当前数据打包为 pre-restore-*.zip 再执行解压，若不清理同样会无限累积。
const maxPreRestoreBackups = 3

// pruneUpgradeBackups 删除 backupDir 下除最近 keep 份 upgrade-*.zip 外的所有旧备份。
func pruneUpgradeBackups(backupDir string, keep int) error {
	return pruneBackupZips(backupDir, "upgrade-*.zip", keep)
}

// prunePreRestoreBackups 删除 backupDir 下除最近 keep 份 pre-restore-*.zip 外的所有旧备份。
func prunePreRestoreBackups(backupDir string, keep int) error {
	return pruneBackupZips(backupDir, "pre-restore-*.zip", keep)
}

// pruneBackupZips 删除 backupDir 下匹配 pattern 的 zip 中除最近 keep 份外的所有旧文件。
// 按文件名（UTC 时间戳，定长字典序即时间序）排序，保留最新的 keep 份。
func pruneBackupZips(backupDir, pattern string, keep int) error {
	matches, err := filepath.Glob(filepath.Join(backupDir, pattern))
	if err != nil {
		return err
	}
	if len(matches) <= keep {
		return nil
	}
	// filepath.Glob 返回已按字典序排序；upgrade-YYYYMMDD-HHMMSS.mmm 字典序即时间序。
	// 保留最后 keep 份（最新），删除其余更旧的。
	for _, old := range matches[:len(matches)-keep] {
		if rmErr := os.Remove(old); rmErr != nil {
			logger.Errorf("dbcore", "[backup-prune] failed to remove old backup %s: %v", old, rmErr)
		} else {
			_ = os.Remove(old + ".manifest.json")
			logger.Infof("dbcore", "[backup-prune] pruned old backup %s", old)
		}
	}

	return nil
}

// writeVersionMarker 将当前 versionID 写入配置库。
func writeVersionMarker() error {
	if err := config.Set(SystemVersionKey, versionID); err != nil {
		logger.Errorf("dbcore", "[upgrade-backup] failed to persist version marker: %v", err)
		return err
	}
	return nil
}

func buildSQLiteDSN(databaseFile string) string {
	if databaseFile == "" {
		databaseFile = ResolveDatabaseFile()
	}

	params := fmt.Sprintf("_busy_timeout=%d&_txlock=immediate", mainSQLiteBusyTimeout.Milliseconds())
	separator := "?"
	if strings.Contains(databaseFile, "?") {
		separator = "&"
	}

	if strings.HasPrefix(databaseFile, "file:") {
		return databaseFile + separator + params
	}

	if databaseFile == ":memory:" {
		return "file::memory:?cache=shared&" + params
	}

	return "file:" + filepath.ToSlash(databaseFile) + separator + params
}

func mainSQLiteOptions() sqlitetune.Options {
	return sqlitetune.Options{
		BusyTimeout:           mainSQLiteBusyTimeout,
		CacheSizeKB:           mainSQLiteCacheSizeKB,
		MMapSizeBytes:         0,
		TempStoreMemory:       false,
		CacheSpill:            true,
		WALAutoCheckpoint:     mainSQLiteWALAutoCheckpoint,
		JournalSizeLimitBytes: mainSQLiteJournalSizeLimit,
		Synchronous:           sqlitetune.SynchronousNormal,
	}
}

// Initialize 显式初始化数据库连接与表结构，仅执行一次。
// 与 GetDBInstance 不同，Initialize 返回错误而非直接退出进程，
// 便于启动生命周期统一处理错误、以及在测试/CLI 命令中做隔离。
func Initialize() error {
	once.Do(func() {
		initErr = doInitialize()
	})
	return initErr
}

// GetDBInstance 返回全局数据库实例。
// 为兼容既有大量调用点，这里保留“出错即退出”的语义；
// 需要错误处理的启动流程应优先调用 Initialize()。
func GetDBInstance() *gorm.DB {
	if err := Initialize(); err != nil {
		logger.Fatalf("dbcore", "Failed to initialize database: %v", err)
	}
	return instance
}

// Close 关闭底层数据库连接，供关闭流程调用。
func Close() error {
	if instance == nil {
		return nil
	}
	if flags.DatabaseType == flags.DatabaseTypeSQLite {
		// 优雅退出时对 SQLite 主库执行 TRUNCATE checkpoint，将 WAL 数据刷回主库并截断 WAL，避免外部文件句柄悬挂或残留未合并事务
		_ = instance.Exec("PRAGMA wal_checkpoint(TRUNCATE)").Error
	}
	sqlDB, err := instance.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

func doInitialize() error {
	var err error

	// 在数据库初始化前执行：如果存在 ./data/backup.zip，则进行恢复逻辑
	func() {
		backupZipPath := filepath.Join(".", "data", "backup.zip")
		if _, statErr := os.Stat(backupZipPath); statErr == nil {
			// 4. 将当前数据快照保存到 ./data/backup/，并保留已有归档。
			// pre-restore 备份失败必须中止恢复：这是恢复流程唯一的回退点，
			// 继续执行会在没有任何回退的情况下清空 ./data（磁盘满/权限问题
			// 恰恰是触发恢复的常见环境），若 backup.zip 本身也损坏则数据
			// 全部丢失。保留 backup.zip 让下一次启动重试。
			backupDir := filepath.Join(".", "data", "backup")
			if err := os.MkdirAll(backupDir, 0755); err != nil {
				logger.Errorf("dbcore", "[restore] failed to create backup dir, aborting restore (backup.zip kept): %v", err)
				return
			}
			tsName := time.Now().UTC().Format("20060102-150405.000")
			bakPath := filepath.Join(backupDir, fmt.Sprintf("pre-restore-%s.zip", tsName))
			// 与升级备份一致：排除 backup 归档目录、backup.zip 自身与 theme-backup（主题历史
			// 备份独立存在，恢复流程不动它，重复打包只会让 zip 膨胀）。
			themeBackupDir := filepath.Join(".", "data", "theme-backup")
			if zipErr := zipDirectoryExcluding("./data", bakPath, map[string]struct{}{backupZipPath: {}, backupDir: {}, themeBackupDir: {}}); zipErr != nil {
				logger.Errorf("dbcore", "[restore] failed to zip current data, aborting restore (backup.zip kept): %v", zipErr)
				return
			}
			logger.Infof("dbcore", "[restore] current data zipped to %s", bakPath)
			// 保留策略：pre-restore 备份同样只保留最近 N 份，防止恢复流程无限累积。
			if err := prunePreRestoreBackups(backupDir, maxPreRestoreBackups); err != nil {
				logger.Errorf("dbcore", "[restore] failed to prune old pre-restore backups: %v", err)
			}

			// 5. 删除数据文件，但保留归档目录和待恢复的 backup.zip。
			if delErr := removeAllInDirExcept("./data", map[string]struct{}{backupZipPath: {}, backupDir: {}}); delErr != nil {
				// 清理不完整时禁止继续解压，避免产生新旧文件混合状态。
				logger.Errorf("dbcore", "[restore] failed to cleanup data dir, aborting restore (backup.zip kept): %v", delErr)
				return
			}

			// 6. 解压 ./data/backup.zip 到 ./data。
			// 解压失败时保留 backup.zip（不进入第 7 步删除），让下次启动重试；
			// 此时 ./data 已被清空，唯一的数据源就是这个包。
			if unzipErr := unzipToDir(backupZipPath, "./data"); unzipErr != nil {
				logger.Errorf("dbcore", "[restore] failed to unzip backup into data, keeping backup.zip for retry: %v", unzipErr)
				return
			}
			logger.Infof("dbcore", "[restore] backup.zip extracted to ./data")

			// 7. 删除 ./data/backup.zip
			if rmErr := os.Remove(backupZipPath); rmErr != nil {
				logger.Errorf("dbcore", "[restore] failed to remove backup.zip: %v", rmErr)
			} else {
				logger.Infof("dbcore", "[restore] backup.zip removed")
			}
			// 8. 删除标记
			_ = os.Remove("./data/mangohub-backup-markup")
			_ = os.Remove("./data/komari-backup-markup")
		}
	}()

	// 统一解析并回填实际使用的 SQLite 数据库文件路径（自动发现并平滑接管存量 ./data/komari.db）
	actualDBFile := ResolveDatabaseFile()
	flags.DatabaseFile = actualDBFile

	// 记录“打开数据库之前”数据库是否已存在，用于区分全新安装与旧版升级。
	// 必须在（可能的）恢复逻辑之后、gorm.Open 之前采集：恢复会解压出旧库，
	// gorm.Open 会创建空库。
	if _, statErr := os.Stat(actualDBFile); statErr == nil {
		dbFileExistedAtStartup = true
	}

	// NOTE: PrepareStmt is deliberately NOT enabled. With MaxOpenConns(1) the
	// cached prepared statements pin the single connection and break manual
	// transactions ("cannot commit transaction - SQL statements in progress"
	// at startup migrations). Revisit only together with a read pool.
	logConfig := &gorm.Config{
		Logger:  logger.NewGormLogger(),
		NowFunc: func() time.Time { return time.Now().UTC() },
	}

	// 根据数据库类型选择不同的连接方式
	switch flags.ApplyDatabaseTypeNormalization() {
	case flags.DatabaseTypeSQLite:
		// _txlock=immediate lets writes acquire their lock before reads can
		// turn into a lock-upgrade conflict. sqlitetune applies the remaining
		// per-connection PRAGMAs whenever database/sql opens a connection.
		dsn := buildSQLiteDSN(flags.DatabaseFile)
		sqlDB, dbErr := sqlitetune.Open(dsn, mainSQLiteOptions())
		if dbErr != nil {
			return fmt.Errorf("open SQLite connection pool: %w", dbErr)
		}
		// SQLite has one writer. Keeping exactly one durable connection also
		// keeps connection-local cache and WAL limits stable for the main DB.
		sqlDB.SetMaxOpenConns(1)
		sqlDB.SetMaxIdleConns(1)
		sqlDB.SetConnMaxLifetime(0)
		sqlDB.SetConnMaxIdleTime(0)

		instance, err = gorm.Open(sqlite.New(sqlite.Config{Conn: sqlDB}), logConfig)
		if err != nil {
			_ = sqlDB.Close()
			return fmt.Errorf("failed to connect to SQLite3 database: %w", err)
		}
		if err := instance.Exec("PRAGMA wal_checkpoint(TRUNCATE)").Error; err != nil {
			logger.Errorf("dbcore", "Failed to checkpoint SQLite WAL at startup: %v", err)
		}
	default:
		return fmt.Errorf("unsupported database type: %s (supported: %s)", flags.DatabaseType, flags.SupportedDatabaseTypes())
	}
	if err := migrations.Run(migrations.Context{DB: instance}); err != nil {
		return fmt.Errorf("failed to run startup migrations: %w", err)
	}
	config.SetDb(instance)

	// 配置库就绪后、执行后续 AutoMigrate 之前：
	// 基于配置中的版本标记检测升级并自动备份 ./data，便于回滚。
	// 没有完整快照时 fail-closed，不能继续执行 schema/data migration。
	if err := backupOnVersionUpgrade(); err != nil {
		return fmt.Errorf("refusing startup without a verified upgrade backup: %w", err)
	}

	// 自动迁移模型
	//
	// 注意：负载/GPU/ping 历史监控数据运行期全部走 metric store（默认 SQLite
	// ./data/metrics.db，或配置的 MySQL/PostgreSQL）。旧的 records /
	// records_long_term / gpu_records / ping_records 表不再建表、不再写入。
	// 若升级时旧表仍存在，管理员可通过升级向导显式导入并清理。
	// models.Record / models.PingRecord / models.GPURecord 结构体仍作为
	// metric store 的读写 DTO 和旧表导入 DTO 保留在 models 包中。
	// models.TrafficReportNotification 同样仅为旧数据库兼容保留，不再建表。

	err = instance.AutoMigrate(
		&models.User{},
		&models.Client{},
		&models.Log{},
		&models.Clipboard{},
		&models.LoadNotification{},
		&models.OfflineNotification{},
		&models.TrafficGuardPolicy{},
		&models.TrafficGuardEvent{},
		&models.PingTask{},
		&models.OidcProvider{},
		&models.MessageSenderProvider{},
		&models.ThemeConfiguration{},
		&models.PluginConfiguration{},
		&models.MiningEarningsSnapshot{},
		&models.SSHKey{},
		&models.SSHTicket{},
	)
	if err != nil {
		return fmt.Errorf("failed to create tables: %w", err)
	}
	if err := instance.AutoMigrate(
		&models.Session{},
	); err != nil {
		logger.Errorf("dbcore", "Failed to create Session table, it may already exist: %v", err)
	}
	if err := instance.AutoMigrate(
		&models.Task{},
		&models.TaskResult{},
	); err != nil {
		logger.Errorf("dbcore", "Failed to create Task and TaskResult table, it may already exist: %v", err)
	}

	return nil
}
