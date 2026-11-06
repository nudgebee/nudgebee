package core

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
)

func TestInstanceHost(t *testing.T) {
	tests := []struct {
		name   string
		labels map[string]string
		want   string
	}{
		{name: "ipv4 with port", labels: map[string]string{"instance": "10.0.0.5:9100"}, want: "10.0.0.5"},
		{name: "ipv6 with port", labels: map[string]string{"instance": "[fe80::1]:9100"}, want: "fe80::1"},
		{name: "no port", labels: map[string]string{"instance": "10.0.0.5"}, want: "10.0.0.5"},
		{name: "absent", labels: map[string]string{}, want: ""},
		{name: "nil", labels: nil, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, instanceHost(tt.labels))
		})
	}
}

func TestResolveVMSubject(t *testing.T) {
	const query = "FROM cloud_resourses cr"
	vmRows := func() *sqlmock.Rows { return sqlmock.NewRows([]string{"id", "name"}) }

	t.Run("instance id and host are passed through", func(t *testing.T) {
		pkgMock.ExpectQuery(query).
			WithArgs(testTenant, "acct-1", "i-0abc", "vm-10.0.0.5", "10.0.0.5").
			WillReturnRows(vmRows().AddRow("res-1", "web-1"))
		got, ok := ResolveVMSubject(ctxForTenant(t, testTenant), "acct-1", VMSubjectInput{
			Labels: map[string]string{"instance": "10.0.0.5:9100", "instance_id": "i-0abc"},
		})
		assert.True(t, ok)
		assert.Equal(t, VMSubject{CloudResourceID: "res-1", Name: "web-1"}, got)
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})

	t.Run("host only", func(t *testing.T) {
		pkgMock.ExpectQuery(query).
			WithArgs(testTenant, "acct-1", "", "vm-10.0.0.5", "10.0.0.5").
			WillReturnRows(vmRows().AddRow("res-1", "web-1"))
		got, ok := ResolveVMSubject(ctxForTenant(t, testTenant), "acct-1", VMSubjectInput{
			Labels: map[string]string{"instance": "10.0.0.5:9100"},
		})
		assert.True(t, ok)
		assert.Equal(t, "res-1", got.CloudResourceID)
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})

	t.Run("miss is not resolved", func(t *testing.T) {
		pkgMock.ExpectQuery(query).WillReturnRows(vmRows())
		_, ok := ResolveVMSubject(ctxForTenant(t, testTenant), "acct-1", VMSubjectInput{
			Labels: map[string]string{"instance": "10.0.0.5:9100"},
		})
		assert.False(t, ok)
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})

	t.Run("query error is not resolved", func(t *testing.T) {
		pkgMock.ExpectQuery(query).WillReturnError(errors.New("boom"))
		_, ok := ResolveVMSubject(ctxForTenant(t, testTenant), "acct-1", VMSubjectInput{
			Labels: map[string]string{"instance": "10.0.0.5:9100"},
		})
		assert.False(t, ok)
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})

	t.Run("no identifier or account skips the query", func(t *testing.T) {
		sc := ctxForTenant(t, testTenant)
		_, ok := ResolveVMSubject(sc, "acct-1", VMSubjectInput{Labels: map[string]string{"alertname": "HighCPU"}})
		assert.False(t, ok)
		_, ok = ResolveVMSubject(sc, "", VMSubjectInput{Labels: map[string]string{"instance": "10.0.0.5:9100"}})
		assert.False(t, ok)
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})

	// The shipped vm-host.yml rules carry only the node-agent's machine id, as the
	// dashed UUID in instance, machine_id and system_uuid (issue #43439).
	const dashed = "ec23d959-e56b-1c88-6956-7d385197e907"
	const stored = "ec23d959e56b1c8869567d385197e907"
	const machineQuery = "cr.meta->>\\$3 = \\$4"
	machineLabels := map[string]string{"instance": dashed, "machine_id": dashed, "system_uuid": dashed, "job": "nudgebee-node-agent"}

	t.Run("machine id attaches when the primary lookup misses", func(t *testing.T) {
		pkgMock.ExpectQuery(query).
			WithArgs(testTenant, "acct-1", "", "vm-"+dashed, dashed).
			WillReturnRows(vmRows())
		pkgMock.ExpectQuery(machineQuery).
			WithArgs(testTenant, "acct-1", "machine_id", stored).
			WillReturnRows(vmRows().AddRow("res-1", "test-iteration-181-forager"))
		got, ok := ResolveVMSubject(ctxForTenant(t, testTenant), "acct-1", VMSubjectInput{Labels: machineLabels})
		assert.True(t, ok)
		assert.Equal(t, VMSubject{CloudResourceID: "res-1", Name: "test-iteration-181-forager"}, got)
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})

	t.Run("machine id read from the instance label alone", func(t *testing.T) {
		pkgMock.ExpectQuery(query).WillReturnRows(vmRows())
		pkgMock.ExpectQuery(machineQuery).
			WithArgs(testTenant, "acct-1", "machine_id", stored).
			WillReturnRows(vmRows().AddRow("res-1", "web-1"))
		_, ok := ResolveVMSubject(ctxForTenant(t, testTenant), "acct-1", VMSubjectInput{
			Labels: map[string]string{"instance": dashed},
		})
		assert.True(t, ok)
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})

	t.Run("a machine id on more than one VM is a miss", func(t *testing.T) {
		pkgMock.ExpectQuery(query).WillReturnRows(vmRows())
		pkgMock.ExpectQuery(machineQuery).
			WillReturnRows(vmRows().AddRow("res-1", "web-1").AddRow("res-2", "web-2"))
		_, ok := ResolveVMSubject(ctxForTenant(t, testTenant), "acct-1", VMSubjectInput{Labels: machineLabels})
		assert.False(t, ok)
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})

	t.Run("no VM carries the machine id", func(t *testing.T) {
		pkgMock.ExpectQuery(query).WillReturnRows(vmRows())
		pkgMock.ExpectQuery(machineQuery).WillReturnRows(vmRows())
		_, ok := ResolveVMSubject(ctxForTenant(t, testTenant), "acct-1", VMSubjectInput{Labels: machineLabels})
		assert.False(t, ok)
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})

	t.Run("an IP match wins and the machine id is not consulted", func(t *testing.T) {
		pkgMock.ExpectQuery(query).WillReturnRows(vmRows().AddRow("res-ip", "by-ip"))
		got, ok := ResolveVMSubject(ctxForTenant(t, testTenant), "acct-1", VMSubjectInput{
			Labels: map[string]string{"instance": "10.0.0.5:9100", "machine_id": dashed},
		})
		assert.True(t, ok)
		assert.Equal(t, "res-ip", got.CloudResourceID)
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})

	t.Run("an instance id that misses never falls back to the machine id", func(t *testing.T) {
		pkgMock.ExpectQuery(query).WillReturnRows(vmRows())
		_, ok := ResolveVMSubject(ctxForTenant(t, testTenant), "acct-1", VMSubjectInput{
			Labels: map[string]string{"instance": dashed, "instance_id": "i-gone", "machine_id": dashed},
		})
		assert.False(t, ok)
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})

	t.Run("a database error on the primary lookup does not fall back", func(t *testing.T) {
		pkgMock.ExpectQuery(query).WillReturnError(errors.New("boom"))
		_, ok := ResolveVMSubject(ctxForTenant(t, testTenant), "acct-1", VMSubjectInput{Labels: machineLabels})
		assert.False(t, ok)
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})

	t.Run("a database error on the machine id lookup is a miss", func(t *testing.T) {
		pkgMock.ExpectQuery(query).WillReturnRows(vmRows())
		pkgMock.ExpectQuery(machineQuery).WillReturnError(errors.New("boom"))
		_, ok := ResolveVMSubject(ctxForTenant(t, testTenant), "acct-1", VMSubjectInput{Labels: machineLabels})
		assert.False(t, ok)
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})
}

func TestMachineIDFromLabels(t *testing.T) {
	const stored = "ec23d959e56b1c8869567d385197e907"
	const dashed = "ec23d959-e56b-1c88-6956-7d385197e907"
	assert.Equal(t, stored, machineIDFromLabels(map[string]string{"machine_id": dashed}, "10.0.0.5"))
	assert.Equal(t, stored, machineIDFromLabels(map[string]string{"system_uuid": dashed}, ""))
	assert.Equal(t, stored, machineIDFromLabels(nil, dashed))
	assert.Equal(t, "", machineIDFromLabels(map[string]string{"machine_id": "not-an-id"}, "10.0.0.5"))
	assert.Equal(t, "", machineIDFromLabels(nil, ""))
}

func TestVMServiceName(t *testing.T) {
	cases := map[string]string{
		"/system.slice/nb-bench-oom.service": "nb-bench-oom.service",
		"/docker/orders-api":                 "orders-api",
		"/system.slice/":                     "",
		"/user.slice/user-1000.slice":        "",
		"/system.slice/a.slice":              "",
		"":                                   "",
	}
	for id, want := range cases {
		if got := VMServiceName(map[string]string{"container_id": id}); got != want {
			t.Errorf("VMServiceName(%q) = %q, want %q", id, got, want)
		}
	}
	if got := VMServiceName(nil); got != "" {
		t.Errorf("nil labels = %q, want empty", got)
	}
}
