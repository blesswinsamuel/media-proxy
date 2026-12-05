package server

import (
	"container/list"
	"context"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"
)

type tenantSemEntry struct {
	tenant string
	sem    *semaphore.Weighted
	budget int64
}

// FairSemaphore enforces both a per-tenant concurrency budget and a global
// concurrency budget using a bounded LRU of per-tenant semaphores so idle
// tenants consume zero unbounded memory and noisy neighbors cannot starve others.
type FairSemaphore struct {
	global       *semaphore.Weighted
	globalBudget int64
	tenantBudget int64
	maxTenants   int

	mu    sync.Mutex
	ll    *list.List
	items map[string]*list.Element
}

func NewFairSemaphore(globalConcurrency, perTenantConcurrency int) *FairSemaphore {
	gb := int64(max(1, globalConcurrency)) * 2
	tb := int64(max(1, perTenantConcurrency)) * 2
	if tb > gb {
		tb = gb
	}
	return &FairSemaphore{
		global:       semaphore.NewWeighted(gb),
		globalBudget: gb,
		tenantBudget: tb,
		maxTenants:   4096,
		ll:           list.New(),
		items:        make(map[string]*list.Element),
	}
}

func (f *FairSemaphore) tenantSem(tenant string) (*semaphore.Weighted, int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if elem, ok := f.items[tenant]; ok {
		f.ll.MoveToFront(elem)
		e := elem.Value.(*tenantSemEntry)
		return e.sem, e.budget
	}
	entry := &tenantSemEntry{
		tenant: tenant,
		sem:    semaphore.NewWeighted(f.tenantBudget),
		budget: f.tenantBudget,
	}
	elem := f.ll.PushFront(entry)
	f.items[tenant] = elem
	for f.ll.Len() > f.maxTenants {
		back := f.ll.Back()
		if back == nil {
			break
		}
		f.ll.Remove(back)
		delete(f.items, back.Value.(*tenantSemEntry).tenant)
	}
	return entry.sem, entry.budget
}

// Acquire acquires the tenant slot first and then the global slot, returning a
// release function and the wait durations for telemetry.
func (f *FairSemaphore) Acquire(ctx context.Context, tenant string, weight int64) (release func(), tenantWait, globalWait time.Duration, usedWeight int64, err error) {
	if weight < 1 {
		weight = 1
	}

	tSem, tBudget := f.tenantSem(tenant)
	tw := min(weight, tBudget)
	tStart := time.Now()
	if err := tSem.Acquire(ctx, tw); err != nil {
		return nil, time.Since(tStart), 0, 0, err
	}
	tenantWait = time.Since(tStart)

	gw := min(weight, f.globalBudget)
	gStart := time.Now()
	if err := f.global.Acquire(ctx, gw); err != nil {
		tSem.Release(tw)
		return nil, tenantWait, time.Since(gStart), 0, err
	}
	globalWait = time.Since(gStart)

	return func() {
		f.global.Release(gw)
		tSem.Release(tw)
	}, tenantWait, globalWait, gw, nil
}
