package clients

import (
	"encoding/json"
	"fmt"
	logger "github.com/dengyie/mangohub/hub/utils/log"
	"math"
	"time"

	"github.com/dengyie/mangohub/hub/database/dbcore"
	"github.com/dengyie/mangohub/hub/database/models"
	"github.com/dengyie/mangohub/hub/database/tasks"
	"github.com/dengyie/mangohub/hub/utils"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"sync"
)

var (
	clientCacheMu   sync.RWMutex
	cachedClients   []models.Client
	cachedHiddenMap map[string]bool
	clientCacheWarm bool
)

// InvalidateClientCache 使客户端信息和隐藏列表缓存失效
func InvalidateClientCache() {
	clientCacheMu.Lock()
	defer clientCacheMu.Unlock()
	clientCacheWarm = false
	cachedClients = nil
	cachedHiddenMap = nil
}

func ensureClientCacheLocked(db *gorm.DB) error {
	if clientCacheWarm {
		return nil
	}
	var cls []models.Client
	if err := db.Find(&cls).Error; err != nil {
		return err
	}
	cachedClients = cls
	cachedHiddenMap = make(map[string]bool, len(cls))
	for _, c := range cls {
		if c.Hidden {
			cachedHiddenMap[c.UUID] = true
		}
	}
	clientCacheWarm = true
	return nil
}

// IsHiddenClient 快速判断指定 UUID 的客户端是否为隐藏节点（O(1) 内存查询）
func IsHiddenClient(clientUUID string) bool {
	clientCacheMu.RLock()
	if clientCacheWarm {
		hidden := cachedHiddenMap[clientUUID]
		clientCacheMu.RUnlock()
		return hidden
	}
	clientCacheMu.RUnlock()

	clientCacheMu.Lock()
	defer clientCacheMu.Unlock()
	db := dbcore.GetDBInstance()
	if err := ensureClientCacheLocked(db); err != nil {
		return false
	}
	return cachedHiddenMap[clientUUID]
}

func DeleteClient(clientUuid string) error {
	db := dbcore.GetDBInstance()
	err := db.Delete(&models.Client{}, "uuid = ?", clientUuid).Error
	if err != nil {
		return err
	}
	InvalidateClientCache()
	return nil
}

func SaveClientInfo(update map[string]interface{}) error {
	db := dbcore.GetDBInstance()
	clientUUID, ok := update["uuid"].(string)
	if !ok || clientUUID == "" {
		return fmt.Errorf("invalid client UUID")
	}

	// 确保更新的字段不为空
	if len(update) == 0 {
		return fmt.Errorf("no fields to update")
	}

	update["updated_at"] = time.Now().UTC()

	toFloat64 := func(value interface{}) (float64, bool) {
		switch typed := value.(type) {
		case float64:
			return typed, true
		case float32:
			return float64(typed), true
		case int:
			return float64(typed), true
		case int8:
			return float64(typed), true
		case int16:
			return float64(typed), true
		case int32:
			return float64(typed), true
		case int64:
			return float64(typed), true
		case uint:
			return float64(typed), true
		case uint8:
			return float64(typed), true
		case uint16:
			return float64(typed), true
		case uint32:
			return float64(typed), true
		case uint64:
			return float64(typed), true
		case json.Number:
			parsed, err := typed.Float64()
			if err != nil {
				return 0, false
			}
			return parsed, true
		default:
			return 0, false
		}
	}

	checkOptionalInt := func(name, key string, maxValue float64) error {
		value, exists := update[key]
		if !exists || value == nil {
			return nil
		}

		numericValue, ok := toFloat64(value)
		if !ok {
			return fmt.Errorf("%s must be a valid number", name)
		}
		if numericValue < 0 || numericValue > maxValue {
			return fmt.Errorf("%s must be a valid non-negative number: %v", name, value)
		}
		return nil
	}

	verify := func(update map[string]interface{}) error {
		if err := checkOptionalInt("Cpu.Cores", "cpu_cores", math.MaxInt-1); err != nil {
			return err
		}
		if err := checkOptionalInt("Cpu.PhysicalCores", "cpu_physical_cores", math.MaxInt-1); err != nil {
			return err
		}
		if err := checkOptionalInt("Ram.Total", "mem_total", math.MaxInt64-1); err != nil {
			return err
		}
		if err := checkOptionalInt("Swap.Total", "swap_total", math.MaxInt64-1); err != nil {
			return err
		}
		if err := checkOptionalInt("Disk.Total", "disk_total", math.MaxInt64-1); err != nil {
			return err
		}
		return nil
	}

	if err := verify(update); err != nil {
		return err
	}

	// normalizeMinerFlags 由 applyClientInfoUpdate 内部统一调用（全部写路径
	// 都经过它），外层不再重复。
	return applyClientInfoUpdate(db, clientUUID, update)
}

// normalizeMinerFlags keeps only real booleans for agent capability flags
// (miner_configured, miner_controllable, net_guard_available). A string or number
// must not reach SQLite: the column is numeric, and a type error would otherwise
// land after the rest of the basic-info row had already been committed.
func normalizeMinerFlags(update map[string]interface{}) error {
	for _, key := range []string{"miner_configured", "miner_controllable", "net_guard_available"} {
		value, ok := update[key]
		if !ok {
			continue
		}
		// JSON null arrives as nil. Leaving the key in the map makes the
		// following split treat it as present, then GORM skips it.
		if value == nil {
			delete(update, key)
			continue
		}
		flag, ok := value.(bool)
		if !ok {
			return fmt.Errorf("%s must be a boolean", key)
		}
		update[key] = flag
	}
	if value, ok := update["net_guard_backend"]; ok {
		if value == nil {
			delete(update, "net_guard_backend")
		} else if s, ok := value.(string); !ok {
			return fmt.Errorf("net_guard_backend must be a string")
		} else {
			update["net_guard_backend"] = s
		}
	}
	return nil
}

// applyClientInfoUpdate writes a basic-info payload.
// GORM Updates(map) skips false/empty-string values, so the capability flags are
// written with an explicit column list and can flip back off. A payload that
// omits a flag leaves the stored value alone, which keeps older agents from
// clearing it. Both writes share one transaction: a failure on the flags must
// not leave the new version and CPU fields committed beside the old capability bits.
func applyClientInfoUpdate(db *gorm.DB, clientUUID string, update map[string]interface{}) error {
	if err := normalizeMinerFlags(update); err != nil {
		return err
	}

	// uuid selects the row. Leaving it in the map makes GORM replace the
	// WHERE clause with that value, so the update matches nothing and still
	// returns success.
	if raw, ok := update["uuid"]; ok {
		if raw != clientUUID {
			return fmt.Errorf("client uuid cannot be changed")
		}
		delete(update, "uuid")
	}

	minerFlags := map[string]interface{}{}
	minerCols := make([]string, 0, 4)
	for _, key := range []string{"miner_configured", "miner_controllable", "net_guard_available", "net_guard_backend"} {
		value, ok := update[key]
		if !ok {
			continue
		}
		minerFlags[key] = value
		minerCols = append(minerCols, key)
		delete(update, key)
	}

	return db.Transaction(func(tx *gorm.DB) error {
		if len(update) > 0 {
			if err := tx.Model(&models.Client{}).Where("uuid = ?", clientUUID).Updates(update).Error; err != nil {
				return err
			}
		}
		if len(minerCols) == 0 {
			InvalidateClientCache()
			return nil
		}
		if err := tx.Model(&models.Client{}).Where("uuid = ?", clientUUID).Select(minerCols).Updates(minerFlags).Error; err != nil {
			return err
		}
		InvalidateClientCache()
		return nil
	})
}

// CreateClient 创建新客户端
func CreateClient() (clientUUID, token string, err error) {
	db := dbcore.GetDBInstance()
	token = utils.GenerateToken()
	clientUUID = uuid.New().String()

	client := models.Client{
		UUID:      clientUUID,
		Token:     token,
		Name:      "client_" + clientUUID[0:8],
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}

	err = db.Create(&client).Error
	if err != nil {
		return "", "", err
	}
	InvalidateClientCache()
	if err := tasks.AddDefaultOnClientUUID(clientUUID); err != nil {
		logger.ErrorArgs("clients", "Failed to apply default-on ping tasks to new client:", err)
	}
	return clientUUID, token, nil
}

func CreateClientWithName(name string) (clientUUID, token string, err error) {
	if name == "" {
		return CreateClient()
	}
	db := dbcore.GetDBInstance()
	token = utils.GenerateToken()
	clientUUID = uuid.New().String()
	client := models.Client{
		UUID:      clientUUID,
		Token:     token,
		Name:      name,
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}

	err = db.Create(&client).Error
	if err != nil {
		return "", "", err
	}
	InvalidateClientCache()
	if err := tasks.AddDefaultOnClientUUID(clientUUID); err != nil {
		logger.ErrorArgs("clients", "Failed to apply default-on ping tasks to new client:", err)
	}
	return clientUUID, token, nil
}

func GetClientByUUID(uuid string) (client models.Client, err error) {
	db := dbcore.GetDBInstance()
	err = db.Where("uuid = ?", uuid).First(&client).Error
	if err != nil {
		return models.Client{}, err
	}
	return client, nil
}

func GetClientTokenByUUID(uuid string) (token string, err error) {
	db := dbcore.GetDBInstance()
	var client models.Client
	err = db.Where("uuid = ?", uuid).First(&client).Error
	if err != nil {
		return "", err
	}
	return client.Token, nil
}

func GetAllClientBasicInfo() (clients []models.Client, err error) {
	clientCacheMu.RLock()
	if clientCacheWarm {
		res := make([]models.Client, len(cachedClients))
		copy(res, cachedClients)
		clientCacheMu.RUnlock()
		return res, nil
	}
	clientCacheMu.RUnlock()

	clientCacheMu.Lock()
	defer clientCacheMu.Unlock()
	db := dbcore.GetDBInstance()
	if err := ensureClientCacheLocked(db); err != nil {
		return nil, err
	}
	res := make([]models.Client, len(cachedClients))
	copy(res, cachedClients)
	return res, nil
}

// RenewClientExpiredAt conditionally extends a client's expiry in one
// compare-and-swap UPDATE: the row is only written when expired_at still
// holds the value the caller read. CheckAndAutoRenewal runs concurrently
// from the connect path and the daily expire job, and both used to blind
// SaveClient off their own snapshot — a node reconnecting exactly as the
// scheduled job fired extended a monthly node by two billing cycles.
func RenewClientExpiredAt(clientUUID string, expectedExpire, newExpire time.Time) (bool, error) {
	db := dbcore.GetDBInstance()
	res := db.Model(&models.Client{}).
		Where("uuid = ? AND expired_at = ?", clientUUID, expectedExpire.UTC()).
		Update("expired_at", newExpire.UTC())
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

var adminEditableClientColumns = map[string]struct{}{
	"name":                {},
	"token":               {},
	"remark":              {},
	"public_remark":       {},
	"group":               {},
	"tags":                {},
	"weight":              {},
	"price":               {},
	"currency":            {},
	"billing_cycle":       {},
	"expired_at":          {},
	"auto_renewal":        {},
	"traffic_limit":       {},
	"traffic_limit_type":  {},
	"hidden":              {},
	"miner_configured":    {},
	"miner_controllable":  {},
	"net_guard_available": {},
	"net_guard_backend":   {},
	"region":              {},
	"cpu_name":            {},
	"virtualization":      {},
	"arch":                {},
	"cpu_cores":           {},
	"cpu_physical_cores":  {},
	"os":                  {},
	"kernel_version":      {},
	"gpu_name":            {},
	"ipv4":                {},
	"ipv6":                {},
	"mem_total":           {},
	"swap_total":          {},
	"disk_total":          {},
	"version":             {},
}

func prepareAdminClientUpdate(updates map[string]interface{}) (string, map[string]interface{}, error) {
	clientUUID, ok := updates["uuid"].(string)
	if !ok || clientUUID == "" {
		return "", nil, fmt.Errorf("invalid client UUID")
	}

	filtered := make(map[string]interface{}, len(updates)+1)
	for key, val := range updates {
		if _, allowed := adminEditableClientColumns[key]; allowed {
			filtered[key] = val
		}
	}
	if len(filtered) == 0 {
		return "", nil, fmt.Errorf("no editable fields to update")
	}

	if v, exists := filtered["traffic_limit"]; exists {
		if val, ok := v.(float64); ok {
			if val < 0 || val > math.MaxInt64-1 {
				return "", nil, fmt.Errorf("traffic_limit must be a valid non-negative int64 value, got %v", val)
			}
		}
	}
	if value, exists := filtered["expired_at"]; exists {
		switch typed := value.(type) {
		case nil:
			filtered["expired_at"] = nil
		case time.Time:
			filtered["expired_at"] = typed.UTC()
		case *time.Time:
			if typed == nil {
				filtered["expired_at"] = nil
			} else {
				filtered["expired_at"] = typed.UTC()
			}
		case string:
			stamp, err := time.Parse(time.RFC3339Nano, typed)
			if err != nil {
				return "", nil, fmt.Errorf("expired_at must be an RFC3339 timestamp with a timezone: %w", err)
			}
			filtered["expired_at"] = stamp.UTC()
		default:
			return "", nil, fmt.Errorf("expired_at must be an RFC3339 timestamp with a timezone")
		}
	}

	filtered["updated_at"] = time.Now().UTC()
	return clientUUID, filtered, nil
}

func SaveClient(updates map[string]interface{}) error {
	db := dbcore.GetDBInstance()
	clientUUID, filtered, err := prepareAdminClientUpdate(updates)
	if err != nil {
		return err
	}
	return saveClient(db, clientUUID, filtered)
}

// saveClient is the admin edit write. clientUUID is the row being edited;
// a different uuid inside updates is rejected instead of selecting a new row.
// Miner flags share the basic-info path so false is stored and a later
// failure rolls the name back with them. Every other field stays on
// Updates(map): selecting the whole payload would zero unsent columns.
func saveClient(db *gorm.DB, clientUUID string, updates map[string]interface{}) error {
	return applyClientInfoUpdate(db, clientUUID, updates)
}
