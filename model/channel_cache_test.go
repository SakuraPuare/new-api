package model

import (
	"bytes"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupChannelCacheTest(t *testing.T) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() {
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}))

	previousDB := DB
	previousMemoryCacheEnabled := common.MemoryCacheEnabled
	channelSyncLock.Lock()
	previousRoutes, previousChannels := group2model2channels, channelsIDM
	previousConfigs := channel2advancedCustomConfig
	group2model2channels, channelsIDM, channel2advancedCustomConfig = nil, nil, nil
	channelSyncLock.Unlock()
	previousAliases := taskAliasViewPtr.Load()
	DB = db
	common.MemoryCacheEnabled = true
	t.Cleanup(func() {
		DB = previousDB
		common.MemoryCacheEnabled = previousMemoryCacheEnabled
		channelSyncLock.Lock()
		group2model2channels, channelsIDM = previousRoutes, previousChannels
		channel2advancedCustomConfig = previousConfigs
		channelSyncLock.Unlock()
		taskAliasViewPtr.Store(previousAliases)
		InvalidatePricingCache()
	})
}

func TestInitChannelCacheRoutesWithoutMatchingAbilities(t *testing.T) {
	setupChannelCacheTest(t)
	channel := Channel{
		Id: 1, Key: "key", Status: common.ChannelStatusEnabled,
		Group: "new-group,another-group", Models: "model-a,model-b",
	}
	require.NoError(t, DB.Create(&channel).Error)
	// Neither cached group exists in abilities, and the stale ability model
	// must not become a route or be rewritten by cache initialization.
	ability := Ability{Group: "stale-group", Model: "stale-model", ChannelId: channel.Id, Enabled: true}
	require.NoError(t, DB.Create(&ability).Error)

	InitChannelCache()

	for _, group := range []string{"new-group", "another-group"} {
		for _, model := range []string{"model-a", "model-b"} {
			selected, err := GetRandomSatisfiedChannel(group, model, 0, nil)
			require.NoError(t, err)
			require.NotNil(t, selected, "missing route %s/%s", group, model)
			assert.Equal(t, channel.Id, selected.Id)
		}
	}
	selected, err := GetRandomSatisfiedChannel("stale-group", "stale-model", 0, nil)
	require.NoError(t, err)
	assert.Nil(t, selected)
	var abilities []Ability
	require.NoError(t, DB.Find(&abilities).Error)
	require.Len(t, abilities, 1)
	assert.Equal(t, ability, abilities[0])
}

func TestInitChannelCacheReadFailurePreservesRoutes(t *testing.T) {
	setupChannelCacheTest(t)
	channel := Channel{
		Id: 1, Key: "key", Status: common.ChannelStatusEnabled,
		Group: "cached-group", Models: "cached-model",
	}
	require.NoError(t, DB.Create(&channel).Error)
	InitChannelCache()
	before, err := GetRandomSatisfiedChannel("cached-group", "cached-model", 0, nil)
	require.NoError(t, err)
	require.NotNil(t, before)

	// A real, deterministic SQLite read error must not publish an empty cache.
	require.NoError(t, DB.Migrator().DropTable(&Channel{}))
	var errorLog, successLog bytes.Buffer
	common.LogWriterMu.Lock()
	previousErrorWriter, previousWriter := gin.DefaultErrorWriter, gin.DefaultWriter
	gin.DefaultErrorWriter, gin.DefaultWriter = &errorLog, &successLog
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultErrorWriter, gin.DefaultWriter = previousErrorWriter, previousWriter
		common.LogWriterMu.Unlock()
	})

	InitChannelCache()

	after, err := GetRandomSatisfiedChannel("cached-group", "cached-model", 0, nil)
	require.NoError(t, err)
	assert.Same(t, before, after)
	cached, err := CacheGetChannel(channel.Id)
	require.NoError(t, err)
	assert.Same(t, before, cached)
	assert.Contains(t, errorLog.String(), "no such table: channels")
	assert.Empty(t, successLog.String())
}

func TestInitChannelCacheExcludesDisabledChannels(t *testing.T) {
	setupChannelCacheTest(t)
	channel := Channel{
		Id: 1, Key: "key", Status: common.ChannelStatusEnabled,
		Group: "cached-group", Models: "cached-model",
	}
	require.NoError(t, DB.Create(&channel).Error)
	InitChannelCache()
	selected, err := GetRandomSatisfiedChannel("cached-group", "cached-model", 0, nil)
	require.NoError(t, err)
	require.NotNil(t, selected)
	require.NoError(t, DB.Model(&channel).Update("status", common.ChannelStatusManuallyDisabled).Error)

	InitChannelCache()

	selected, err = GetRandomSatisfiedChannel("cached-group", "cached-model", 0, nil)
	require.NoError(t, err)
	assert.Nil(t, selected)
	cached, err := CacheGetChannel(channel.Id)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusManuallyDisabled, cached.Status)
}

func TestInitChannelCacheEmptySnapshotRemovesRoutes(t *testing.T) {
	setupChannelCacheTest(t)
	channel := Channel{
		Id: 1, Key: "key", Status: common.ChannelStatusEnabled,
		Group: "cached-group", Models: "cached-model",
	}
	require.NoError(t, DB.Create(&channel).Error)
	InitChannelCache()
	selected, err := GetRandomSatisfiedChannel("cached-group", "cached-model", 0, nil)
	require.NoError(t, err)
	require.NotNil(t, selected)
	require.NoError(t, DB.Delete(&channel).Error)

	InitChannelCache()

	selected, err = GetRandomSatisfiedChannel("cached-group", "cached-model", 0, nil)
	require.NoError(t, err)
	assert.Nil(t, selected)
	_, err = CacheGetChannel(channel.Id)
	assert.Error(t, err)
}

func TestInitChannelCachePreservesPollingPosition(t *testing.T) {
	setupChannelCacheTest(t)
	channel := Channel{
		Id: 1, Key: "first-key\nsecond-key", Status: common.ChannelStatusEnabled,
		Group: "cached-group", Models: "cached-model",
		ChannelInfo: ChannelInfo{
			IsMultiKey: true, MultiKeySize: 2, MultiKeyMode: constant.MultiKeyModePolling,
		},
	}
	require.NoError(t, DB.Create(&channel).Error)
	InitChannelCache()
	cached, err := CacheGetChannel(channel.Id)
	require.NoError(t, err)
	key, index, keyErr := cached.GetNextEnabledKey()
	require.Nil(t, keyErr)
	assert.Equal(t, "first-key", key)
	assert.Equal(t, 0, index)

	InitChannelCache()

	cached, err = CacheGetChannel(channel.Id)
	require.NoError(t, err)
	key, index, keyErr = cached.GetNextEnabledKey()
	require.Nil(t, keyErr)
	assert.Equal(t, "second-key", key)
	assert.Equal(t, 1, index)
}
