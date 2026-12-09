package sl1client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Shape from an SL1 12.3.14 trial: GET /api/device?extended_fetch=1.
const devicePageFixture = `{"searchspec":{},"total_matched":294,"total_returned":3,"result_set":{
 "/api/device/1294":{"name":"FL1-Linux-02","ip":"172.31.75.58","organization":"/api/organization/4"},
 "/api/device/425":{"name":"ip-172-31-78-149","ip":"172.31.78.149","organization":"/api/organization/41"},
 "/api/device_group/9":{"name":"not a device","organization":"/api/organization/4"}}}`

func TestListDevices_SendsFiltersAndParsesThePage(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.RawQuery
		_, _ = w.Write([]byte(devicePageFixture))
	}))
	defer srv.Close()

	page, err := Config{Key: "dev", BaseURL: srv.URL}.ListDevices(context.Background(),
		DeviceFilter{Org: "4", Name: "FL1-Linux-02", NameContains: "Linux", IP: "172.31.75.58", Limit: 50, Offset: 100})
	require.NoError(t, err)
	assert.Equal(t, "extended_fetch=1&filter.ip=172.31.75.58&filter.name=FL1-Linux-02&filter.name.contains=Linux&filter.organization=4&limit=50&offset=100", got)
	assert.Equal(t, 294, page.TotalMatched)
	assert.Equal(t, []Device{
		{ID: "1294", Name: "FL1-Linux-02", IP: "172.31.75.58", OrgID: "4"},
		{ID: "425", Name: "ip-172-31-78-149", IP: "172.31.78.149", OrgID: "41"},
	}, page.Devices, "sorted by name; a non-device URI is dropped; each device keeps its own organization")
}

func TestListDevices_CapsTheLimitAndRefusesANonNumericOrg(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query().Get("limit")
		_, _ = w.Write([]byte(`{"total_matched":0,"result_set":{}}`))
	}))
	defer srv.Close()
	_, err := Config{Key: "dev2", BaseURL: srv.URL}.ListDevices(context.Background(), DeviceFilter{Limit: 10000})
	require.NoError(t, err)
	assert.Equal(t, "500", got)

	_, err = Config{Key: "dev2", BaseURL: srv.URL}.ListDevices(context.Background(), DeviceFilter{Org: "4 OR 1=1"})
	assert.Error(t, err)
}

func TestOrganizationID_IsExact(t *testing.T) {
	assert.Equal(t, "4", OrganizationID("/api/organization/4"))
	assert.Equal(t, "41", OrganizationID("/api/organization/41"))
	for _, bad := range []string{"", "/api/organization/", "/api/organization/4/x", "/api/device/4", "4"} {
		assert.Equal(t, "", OrganizationID(bad), bad)
	}
}

// A request that never got a slot did not talk to SL1, so its error must not read
// as a timeout talking to SL1 (a breaker would trip on that).
func TestSlotWaitIsItsOwnError(t *testing.T) {
	release := make(chan struct{})
	cfg := Config{Key: "slots", ViaForager: true,
		ProxyTransport: func(context.Context, string, string, http.Header, []byte) (int, http.Header, []byte, error) {
			<-release
			return 200, nil, []byte(`{}`), nil
		}}
	for i := 0; i < MaxConcurrentPerIntegration; i++ {
		go func() { _ = cfg.Probe(context.Background()) }()
	}
	time.Sleep(50 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err := cfg.Probe(ctx)
	close(release)
	require.ErrorIs(t, err, ErrSlotWait)
	assert.False(t, errors.Is(err, context.DeadlineExceeded))
}

func TestConcurrencyFromEnv(t *testing.T) {
	assert.Equal(t, 4, concurrencyFromEnv(""))
	assert.Equal(t, 8, concurrencyFromEnv(" 8 "))
	for _, bad := range []string{"0", "-1", "abc", "65"} {
		assert.Equal(t, 4, concurrencyFromEnv(bad), bad)
	}
}
