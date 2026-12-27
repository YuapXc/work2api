package runtime

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"work2api/internal/core/provider"
	"work2api/internal/workbuddy/billing"
	"work2api/internal/workbuddy/credentials"
	"work2api/internal/workbuddy/pool"
)

func (r *Runtime) billingGuard() *provider.MaintenanceGuard {
	r.creditMu.Lock()
	defer r.creditMu.Unlock()
	if r.maintenanceGuard == nil {
		path := ""
		if r.cfg != nil && r.cfg.DataDir != "" {
			path = filepath.Join(r.cfg.DataDir, ".workbuddy-maintenance.json")
		}
		r.maintenanceGuard = provider.NewMaintenanceGuard(path)
	}
	return r.maintenanceGuard
}
func (r *Runtime) observeBilling(uid string, mgr *credentials.Manager, err error) {
	if r.Manager(uid) != mgr || errors.Is(err, context.Canceled) {
		return
	}
	identity, e := mgr.MaintenanceIdentity()
	if e != nil {
		return
	}
	g := r.billingGuard()
	g.State(uid, identity)
	kind := ""
	hard := errors.Is(err, credentials.ErrLoginRequired)
	if err != nil {
		kind = "temporary"
		var q *billing.QueryError
		if errors.As(err, &q) {
			kind = q.Kind
		}
		if hard {
			kind = "authorization_expired"
		}
	}
	g.Observe(uid, identity, kind, hard)
}
func (r *Runtime) prepareBillingMaintenance(ctx context.Context, acc *pool.Account) error {
	mgr := r.Manager(acc.UID)
	if mgr == nil {
		return errors.New("账号不存在")
	}
	identity, err := mgr.MaintenanceIdentity()
	if err != nil {
		return err
	}
	_, err = r.billingGuard().Recover(ctx, acc.UID, identity, func(ctx context.Context) error { return r.refreshCreditsFor(ctx, r.db, acc, mgr) })
	return err
}
func (r *Runtime) checkinAccount(ctx context.Context, acc *pool.Account) (billing.CheckinResult, error) {
	if _, running := r.checkingIn.LoadOrStore(acc.UID, true); running {
		return billing.CheckinResult{}, provider.ErrMaintenancePaused
	}
	defer r.checkingIn.Delete(acc.UID)
	if err := r.prepareBillingMaintenance(ctx, acc); err != nil {
		return billing.CheckinResult{}, err
	}
	mgr := r.Manager(acc.UID)
	if mgr == nil {
		return billing.CheckinResult{}, errors.New("账号不存在")
	}
	headers, err := mgr.GetHeadersContext(ctx)
	if err != nil {
		r.observeBilling(acc.UID, mgr, err)
		return billing.CheckinResult{}, err
	}
	identity, _ := mgr.MaintenanceIdentity()
	valid := func() bool {
		current, _ := mgr.MaintenanceIdentity()
		return current == identity && r.Manager(acc.UID) == mgr
	}
	day := today()
	if pending, _ := r.checkinPending.Load(acc.UID); pending != nil {
		if pending == day {
			status, err := billing.CheckinStatus(ctx, mgr)
			if err != nil || !valid() {
				if err != nil && valid() {
					return billing.CheckinResult{Outcome: "pending"}, err
				}
				return billing.CheckinResult{Outcome: "pending"}, &billing.QueryError{Kind: "checkin_pending"}
			}
			if status.Outcome != "available" {
				r.checkinPending.Delete(acc.UID)
				return status, nil
			}
		}
		r.checkinPending.Delete(acc.UID)
	}
	res, err := BillingCheckin(ctx, mgr)
	var query *billing.QueryError
	if errors.As(err, &query) && query.Kind == "login_expired" && valid() && ctx.Err() == nil {
		rejected := strings.TrimPrefix(headers["Authorization"], "Bearer ")
		if refreshErr := mgr.RefreshBillingAuthorization(ctx, rejected); refreshErr != nil {
			err = refreshErr
		} else if r.Manager(acc.UID) == mgr {
			identity, _ = mgr.MaintenanceIdentity()
			res, err = BillingCheckin(ctx, mgr)
		}
	}
	if errors.As(err, &query) && query.Kind == "checkin_pending" {
		r.checkinPending.Store(acc.UID, day)
		if valid() && ctx.Err() == nil {
			if status, statusErr := billing.CheckinStatus(ctx, mgr); statusErr == nil && valid() && status.Outcome != "available" {
				r.checkinPending.Delete(acc.UID)
				return status, nil
			}
		}
		res.Outcome = "pending"
		return res, err
	}
	current, _ := mgr.MaintenanceIdentity()
	if current != identity || r.Manager(acc.UID) != mgr {
		return billing.CheckinResult{}, provider.ErrMaintenancePaused
	}
	if !errors.As(err, &query) || query.Kind != "checkin_offline" {
		r.observeBilling(acc.UID, mgr, err)
	}
	if err == nil && res.OK {
		r.RefreshCreditsFor(ctx, r.db, acc)
	}
	return res, err
}
func maintenancePaused(err error) bool {
	var query *billing.QueryError
	authorization := errors.As(err, &query) && (query.Kind == "unauthorized" || query.Kind == "login_expired" || query.Kind == "credential")
	return authorization || errors.Is(err, provider.ErrMaintenancePaused) || errors.Is(err, provider.ErrMaintenanceLogin) || errors.Is(err, credentials.ErrLoginRequired) || errors.Is(err, credentials.ErrRenewalPaused)
}
