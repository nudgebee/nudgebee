package event

import (
	"testing"

	"nudgebee/services/forecast/keys"

	"github.com/stretchr/testify/assert"
)

func TestIsPVCResizeResolvable(t *testing.T) {
	for _, key := range []string{"KubePersistentVolumeFillingUp", "KubernetesVolumeOutOfDiskSpace", keys.DiskSaturationPredicted, keys.DiskSaturationSLOBreached} {
		assert.True(t, isPVCResizeResolvable(key), key)
	}
	for _, key := range []string{keys.MemorySaturationPredicted, keys.CPUSaturationPredicted, "KubePodCrashLooping"} {
		assert.False(t, isPVCResizeResolvable(key), key)
	}
	assert.False(t, isCPUThrottlingResolvable(keys.DiskSaturationPredicted), "a disk alert never gets the CPU fix")
	assert.False(t, isMemoryLimitResolvable(keys.DiskSaturationPredicted), "a disk alert never gets the memory fix")
}

func fakeVolumeExpansion(t *testing.T, class string, allowed bool, err error) {
	t.Helper()
	orig := volumeExpansion
	t.Cleanup(func() { volumeExpansion = orig })
	volumeExpansion = func(string, string, string) (string, bool, error) { return class, allowed, err }
}

// Read when the fix is applied: an admin who turns expansion on is not refused again.
func TestCheckVolumeExpansion(t *testing.T) {
	fakeVolumeExpansion(t, "gp3", true, nil)
	assert.NoError(t, checkVolumeExpansion("acc", "kafka", "data-kafka-0"))

	fakeVolumeExpansion(t, "standard", false, nil)
	err := checkVolumeExpansion("acc", "kafka", "data-kafka-0")
	assert.ErrorContains(t, err, `StorageClass "standard"`)
	assert.ErrorContains(t, err, "does not allow volume expansion")

	fakeVolumeExpansion(t, "", false, errExpansionUnknown)
	assert.NoError(t, checkVolumeExpansion("acc", "kafka", "data-kafka-0"), "an unreachable cluster does not block the fix")
}
