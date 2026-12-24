package model

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"strconv"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func TestRequestPolicyDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(":memory:")
			case "mysql":
				dsn := os.Getenv("TEST_MYSQL_DSN")
				if dsn == "" {
					t.Skip("TEST_MYSQL_DSN not configured")
				}
				driver = mysql.Open(dsn)
			case "postgres":
				dsn := os.Getenv("TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("TEST_POSTGRES_DSN not configured")
				}
				driver = postgres.Open(dsn)
			}
			db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: "policy_test_"}})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(1)
			previousDB, previousType, previousSnapshot := DB, common.MainDatabaseType(), CurrentRequestPolicy()
			common.OptionMapRWMutex.Lock()
			previousOptions := maps.Clone(common.OptionMap)
			common.OptionMap = maps.Clone(previousSnapshot.Options)
			common.OptionMapRWMutex.Unlock()
			DB = db
			common.SetMainDatabaseType(common.DatabaseType(dialect))
			initCol()
			t.Cleanup(func() {
				require.NoError(t, db.Migrator().DropTable(&Option{}))
				for k, v := range previousSnapshot.Options {
					require.NoError(t, updateOptionMap(k, v))
				}
				requestPolicySnapshot.Store(previousSnapshot)
				common.OptionMapRWMutex.Lock()
				common.OptionMap = previousOptions
				common.OptionMapRWMutex.Unlock()
				DB = previousDB
				common.SetMainDatabaseType(previousType)
				initCol()
				require.NoError(t, sqlDB.Close())
			})
			require.NoError(t, db.AutoMigrate(&Option{}))
			var version string
			query := "SELECT version()"
			if dialect == "sqlite" {
				query = "SELECT sqlite_version()"
			}
			require.NoError(t, db.Raw(query).Scan(&version).Error)
			t.Logf("database version: %s", version)
			const key = ResponsesFirstEventCanaryOptionKey
			const enabled = `{"enabled":true,"channel_id":143,"user_id":9,"percent":5,"deadline_seconds":180}`
			assert.Nil(t, CurrentRequestPolicy().ResponsesFirstEventCanary)
			require.NoError(t, UpdateOption(key, enabled))
			pinned := CurrentRequestPolicy().ResponsesFirstEventCanary
			require.NotNil(t, pinned)
			assert.Equal(t, ResponsesFirstEventCanaryConfig{Enabled: true, ChannelID: 143, UserID: 9, Percent: 5, DeadlineSeconds: 180}, *pinned)
			for _, bad := range []string{
				`{}`, `{"enabled":null}`, `{"enabled":true,"channel_id":143,"percent":5}`,
				`{"enabled":true,"user_id":9,"channel_id":143,"percent":101}`,
				`{"enabled":true,"user_id":9,"channel_id":143,"percent":5,"deadline_seconds":9223372037}`,
				`{"enabled":true,"user_id":9,"channel_id":143,"percent":5,"progress_idle_seconds":-1}`,
				`{"enabled":true,"user_id":9,"channel_id":143,"percent":5,"progress_idle_seconds":9223372037}`,
			} {
				require.Error(t, UpdateOption(key, bad))
				assert.Same(t, pinned, CurrentRequestPolicy().ResponsesFirstEventCanary)
			}
			var canaryRow Option
			require.NoError(t, db.Where(map[string]any{"key": key}).First(&canaryRow).Error)
			assert.Equal(t, enabled, canaryRow.Value)
			require.NoError(t, db.Model(&canaryRow).Update("value", "{").Error)
			loadOptionsFromDatabase()
			assert.Equal(t, pinned, CurrentRequestPolicy().ResponsesFirstEventCanary, "keep the last effective policy on invalid reload")
			require.NoError(t, db.Model(&canaryRow).Update("value", `{"enabled":false}`).Error)
			loadOptionsFromDatabase()
			require.NotNil(t, CurrentRequestPolicy().ResponsesFirstEventCanary)
			assert.False(t, CurrentRequestPolicy().ResponsesFirstEventCanary.Enabled)
			assert.True(t, pinned.Enabled, "policy captured by an ongoing request is immutable")
			require.NoError(t, db.Delete(&canaryRow).Error)
			loadOptionsFromDatabase()
			assert.Nil(t, CurrentRequestPolicy().ResponsesFirstEventCanary, "removing the override restores environment fallback")
			rules := `[{"name":"session","model_regex":[".*"],"key_sources":[{"type":"request_header","key":"X-Session"}],"ttl_seconds":0,"skip_retry_on_failure":false,"include_using_group":false,"param_override_template":{"temperature":0},"future_field":{"enabled":false}}]`
			require.NoError(t, UpdateRequestPolicyOptions(map[string]string{"RetryTimes": "2", "channel_affinity_setting.rules": rules}))
			assert.Equal(t, 2, CurrentRequestPolicy().RetryTimes)
			assert.Equal(t, 2, common.RetryTimes, "the runtime global follows the same write")
			require.NoError(t, UpdateOption("AutomaticRetryStatusCodes", "429,500-503"))
			assert.Equal(t, "429,500-503", CurrentRequestPolicy().Options["AutomaticRetryStatusCodes"])
			assert.Equal(t, "429,500-503", operation_setting.AutomaticRetryStatusCodesToString())
			assert.Error(t, UpdateRequestPolicyOptions(map[string]string{"request_policy_setting.mode": "off"}), "the removed mode switch is not a policy option")
			assert.False(t, CurrentRequestPolicy().Affinity.Rules[0].SkipRetryOnFailure)
			assert.Equal(t, rules, CurrentRequestPolicy().Options["channel_affinity_setting.rules"])
			loadOptionsFromDatabase()
			loadOptionsFromDatabase()
			assert.Equal(t, rules, CurrentRequestPolicy().Options["channel_affinity_setting.rules"], "legacy rule JSON survives reloads without dropping extension fields")
			require.NoError(t, UpdateRequestPolicyOptions(map[string]string{"channel_affinity_setting.session_mode": "strict"}))
			loadOptionsFromDatabase()
			loadOptionsFromDatabase()
			assert.Equal(t, "strict", CurrentRequestPolicy().Affinity.SessionMode)
			assert.Equal(t, rules, CurrentRequestPolicy().Options["channel_affinity_setting.rules"], "a global mode never rewrites rule fields")
			snapshot := CurrentRequestPolicy()
			assert.Error(t, UpdateRequestPolicyOptions(map[string]string{"channel_affinity_setting.session_mode": "unknown"}))
			assert.Same(t, snapshot, CurrentRequestPolicy())
			for _, value := range []string{"-1", "1.5", "bad", strconv.Itoa(math.MaxInt)} {
				assert.Error(t, UpdateRequestPolicyOptions(map[string]string{"RetryTimes": value}))
				assert.Same(t, snapshot, CurrentRequestPolicy())
			}
			assert.Error(t, UpdateRequestPolicyOptions(map[string]string{"channel_affinity_setting.rules": "[", "RetryTimes": "8"}))
			assert.Same(t, snapshot, CurrentRequestPolicy())
			var option Option
			require.NoError(t, db.Where(map[string]any{"key": "RetryTimes"}).First(&option).Error)
			assert.Equal(t, "2", option.Value)
			require.NoError(t, db.Callback().Update().Before("gorm:update").Register("policy_fail", func(tx *gorm.DB) {
				if tx.Statement.Table == "policy_test_options" {
					tx.AddError(errors.New("save rejected"))
				}
			}))
			assert.Error(t, UpdateRequestPolicyOptions(map[string]string{"RetryTimes": "8", "channel_affinity_setting.session_mode": "off"}))
			assert.Same(t, snapshot, CurrentRequestPolicy())
			require.NoError(t, db.Callback().Update().Remove("policy_fail"))
			option = Option{}
			require.NoError(t, db.Where(map[string]any{"key": "RetryTimes"}).First(&option).Error)
			assert.Equal(t, "2", option.Value)
			loadOptionsFromDatabase()
			assert.Equal(t, "strict", CurrentRequestPolicy().Affinity.SessionMode, "a failed save keeps the persisted global mode")
		})
	}
}

func TestResponsesInitialBufferConfig(t *testing.T) {
	for _, tc := range []struct {
		ms, bytes int
		valid     bool
	}{
		{0, 0, true}, {25, 256, true}, {1000, 65536, true},
		{10, 0, false}, {0, 8, false}, {-10, 32, false}, {10, -1, false}, {1001, 128, false}, {10, 65537, false},
	} {
		t.Run(fmt.Sprintf("%dms_%dbytes", tc.ms, tc.bytes), func(t *testing.T) {
			raw := fmt.Sprintf(`{"enabled":true,"user_id":1,"channel_id":143,"percent":1,"initial_buffer_ms":%d,"initial_buffer_bytes":%d}`, tc.ms, tc.bytes)
			config, err := parseResponsesFirstEventCanary(raw)
			if !tc.valid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.ms, config.InitialBufferMS)
			require.Equal(t, tc.bytes, config.InitialBufferBytes)
		})
	}
}
