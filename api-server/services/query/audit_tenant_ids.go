package query

import (
	"regexp"
	"strings"
	"sync"
	"time"

	"nudgebee/services/internal/database"
	"nudgebee/services/security"
)

// Tenant ids never leave the audit queries (#43412). An audit row can carry a
// tenant id anywhere: in a stored row's state, a target, or free text such as
// a command, its output or a ticket body, and not always the row's own tenant.
// hideTenantIdsInRows replaces every tenant's id in the page being returned;
// the audit table keeps every value as written.
//
// It runs in Go on the page rather than in SQL: a pattern over every tenant id
// applied by Postgres runs on every row in scope before LIMIT, 87 s for one
// page of the busiest prod tenant's log.

const auditTenantIdPlaceholder = "hidden"

var auditUUIDPattern = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// auditTenantIdsTTL bounds how long a new tenant's id can go unrecognised. The
// caller's own tenant id is always recognised, whatever the cache holds.
const auditTenantIdsTTL = 5 * time.Minute

type tenantIdCache struct {
	mu        sync.Mutex
	ids       map[string]struct{}
	loadedAt  time.Time
	reloading bool
}

var auditTenantIds tenantIdCache

// loadAllTenantIds is a variable so tests can supply the tenant list.
var loadAllTenantIds = func() (map[string]struct{}, error) {
	manager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, err
	}
	var rows []string
	if err := manager.Db.Select(&rows, `SELECT id::text FROM tenant`); err != nil {
		return nil, err
	}
	ids := make(map[string]struct{}, len(rows))
	for _, id := range rows {
		ids[strings.ToLower(id)] = struct{}{}
	}
	return ids, nil
}

// get returns the cached tenant ids. The first load holds the lock, so
// concurrent callers wait for it. Afterwards a stale set is reloaded by one
// caller outside the lock while the others keep the stale set, and a failed
// reload keeps the previous set and is retried on the next call.
func (c *tenantIdCache) get(ctx *security.RequestContext) map[string]struct{} {
	c.mu.Lock()
	if c.ids == nil {
		defer c.mu.Unlock()
		ids, err := loadAllTenantIds()
		if err != nil {
			logTenantIdLoadError(ctx, err)
			return nil
		}
		c.ids, c.loadedAt = ids, time.Now()
		return c.ids
	}
	if c.reloading || time.Since(c.loadedAt) < auditTenantIdsTTL {
		ids := c.ids
		c.mu.Unlock()
		return ids
	}
	c.reloading = true
	stale := c.ids
	c.mu.Unlock()

	var ids map[string]struct{}
	var err error
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.reloading = false
		if err == nil && ids != nil {
			c.ids, c.loadedAt = ids, time.Now()
		}
	}()
	ids, err = loadAllTenantIds()
	if err != nil {
		logTenantIdLoadError(ctx, err)
		return stale
	}
	return ids
}

func logTenantIdLoadError(ctx *security.RequestContext, err error) {
	if ctx != nil {
		ctx.GetLogger().Error("audit: unable to load tenant ids; hiding the caller's tenant id and the last known set", "error", err)
	}
}

func hideTenantIdsInRows(ctx *security.RequestContext, rows []QueryRow) []QueryRow {
	if len(rows) == 0 {
		return rows
	}
	known := auditTenantIds.get(ctx)
	own := ""
	if ctx != nil && ctx.GetSecurityContext() != nil {
		own = strings.ToLower(ctx.GetSecurityContext().GetTenantId())
	}
	if len(known) == 0 && own == "" {
		return rows
	}
	isTenantId := func(id string) bool {
		id = strings.ToLower(id)
		if id == own {
			return true
		}
		_, ok := known[id]
		return ok
	}
	placeholder := []byte(auditTenantIdPlaceholder)
	for _, row := range rows {
		for column, value := range row {
			switch v := value.(type) {
			case string:
				if auditUUIDPattern.MatchString(v) {
					row[column] = auditUUIDPattern.ReplaceAllStringFunc(v, func(id string) string {
						if isTenantId(id) {
							return auditTenantIdPlaceholder
						}
						return id
					})
				}
			case []byte:
				if auditUUIDPattern.Match(v) {
					row[column] = auditUUIDPattern.ReplaceAllFunc(v, func(id []byte) []byte {
						if isTenantId(string(id)) {
							return placeholder
						}
						return id
					})
				}
			}
		}
	}
	return rows
}
