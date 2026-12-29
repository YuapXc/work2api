package pool

import (
	"sync"
	"testing"
)

func TestFreeWindowFixedPeriodsAndIsolation(t *testing.T) {
	a := &Account{UID: "intl", Profile: "intl-work", Enabled: true}
	p := &Pool{accounts: []*Account{a, {UID: "cn", Profile: "cn-work"}, {UID: "cli", Profile: "intl-cli"}}}
	const start = 1_800_000_000.0
	for _, account := range p.accounts {
		for _, model := range []string{FreeKimi, FreeDeepSeek, FreeKimi + "-paid", FreeDeepSeek + "-sg"} {
			p.ObserveFree(account, model, start, 100)
			p.ObserveFree(account, model, start+3600, 20)
		}
	}
	got := p.WindowEstimates(start + 3601)
	w := got[a.UID]
	if len(got) != 1 || len(w) != 2 || w[0].Limit != 50_000_000 || w[0].Reset != start+86400 || w[0].Used != 120 || w[1].Limit != 25_000_000 || w[1].Reset != start+18000 || w[1].Used != 120 {
		t.Fatal(got)
	}
	w = p.WindowEstimates(start + 18000)[a.UID]
	if w[1].Used != 0 || w[1].Reset != 0 || w[0].Used != 120 {
		t.Fatal(w)
	}
	p.ObserveFree(a, FreeKimi, start+21000, 9)
	w = p.WindowEstimates(start + 21000)[a.UID]
	if w[1].Used != 9 || w[1].Reset != start+39000 {
		t.Fatal(w)
	}
	if got := p.WindowEstimates(start + 21000 + 86400); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestFreeWindowOrderOnlyWithinFreeProduct(t *testing.T) {
	now := nowSec()
	a := &Account{UID: "early", Enabled: true, Profile: "intl-work"}
	b := &Account{UID: "later", Enabled: true, Profile: "intl-work", CreditPackages: pkgWith(90, now+120)}
	p := &Pool{accounts: []*Account{a, b}}
	p.ObserveFree(a, FreeDeepSeek, now-3600, 50_000_001)
	p.ObserveFree(b, FreeDeepSeek, now-60, 123)
	costs := map[string]float64{a.UID: 0, b.UID: 0}
	free := map[string]bool{a.UID: true, b.UID: true}
	if got := p.PickForModel(FreeDeepSeek, nil, costs, 7, free); got != a {
		t.Fatal("estimated cap excluded an earlier window")
	}
	if got := p.PickForModel(FreeKimi, nil, costs, 7, free); got != b {
		t.Fatal("window affected unrelated model")
	}
	if got := p.PickForModel(FreeDeepSeek, nil, nil, 7, free); got != b {
		t.Fatal("cost-blind policy changed")
	}
	b.Profile = "cn-work"
	if got := p.PickForModel(FreeDeepSeek, nil, costs, 7, free); got != b {
		t.Fatal("mixed region priority lost")
	}
	delete(free, a.UID)
	costs[a.UID] = 1
	if got := p.PickForModel(FreeDeepSeek, nil, costs, 7, free); got != b {
		t.Fatal("stale estimate overrode current price")
	}
}

func TestFreeWindowConcurrentAccounting(t *testing.T) {
	a := &Account{UID: "intl", Enabled: true, Profile: "intl-work"}
	p := &Pool{accounts: []*Account{a}}
	var wg sync.WaitGroup
	at := nowSec()
	for range 8 {
		wg.Go(func() {
			for range 100 {
				p.ObserveFree(a, FreeDeepSeek, at, 3)
				p.WindowEstimates(at)
			}
		})
	}
	wg.Wait()
	if got := p.WindowEstimates(at)[a.UID][0].Used; got != 2400 {
		t.Fatal(got)
	}
}
