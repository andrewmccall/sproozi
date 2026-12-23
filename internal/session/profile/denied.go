package profile

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/andrewmccall/sproozi/internal/session"
)

// CheckLimits denies a launch whose allowances, asked, do not fit limits,
// each of which gives a capability's usage limit, and false for a capability
// it doesn't grant. When a limit is the only cause, the denial names every
// capability asked for with no limit or a larger one. Those names came from
// the caller, which this executor accepts, so they tell it only which limit
// to lower. A capability not granted, or an allowance that is spent or
// invalid, gets the bare denial, as does every other cause (ADR 0104).
func CheckLimits(asked map[string]session.Allowance, limits ...func(capability string) (session.Allowance, bool)) error {
	var limited []string
	for _, name := range slices.Sorted(maps.Keys(asked)) {
		a, fits := asked[name], true
		for _, limit := range limits {
			most, granted := limit(name)
			if !granted || !a.Valid() {
				return &Rejection{Code: CodeDenied}
			}
			fits = fits && a.Units.Fits(most.Units) && a.CostMicros.Fits(most.CostMicros)
		}
		if !fits {
			limited = append(limited, name)
		}
	}
	if len(limited) > 0 {
		return &Rejection{Code: CodeDenied, Limited: limited}
	}
	return nil
}

// startAction reports an action that starts a launch. Only its denial is a
// refusal of the start.
func startAction(action string) bool { return action == actionPrepare || action == actionActivate }

// validLimited reports a denial's named capabilities as ones an executor may
// answer action with: in order, once each, and all asked for by the launch.
func validLimited(answer response, action string, l session.Launch) bool {
	if len(answer.Limited) == 0 {
		return true
	}
	for i, name := range answer.Limited {
		if _, asked := l.Allowances[name]; !asked || i > 0 && answer.Limited[i-1] >= name {
			return false
		}
	}
	return answer.Error == CodeDenied && startAction(action)
}

// denialReason is why an executor's answer refuses the start of l, or empty
// when it doesn't: only its 403 to a prepare or an activate does. A 401 is
// about the credential, which a new connection replaces. The refusal says
// nothing of an earlier attempt, so the coordinator still has the executor
// show that none can run before it ends the start (ADR 0104).
func denialReason(answer response, status int, action string, l session.Launch) string {
	if answer.Error != CodeDenied || status != http.StatusForbidden || !startAction(action) {
		return ""
	}
	if len(answer.Limited) > 0 {
		return session.RefusalReason(fmt.Sprintf("the cluster refused it, because it has a usage limit for %s and this session "+
			"has none or a larger one", strings.Join(answer.Limited, ", ")))
	}
	reason := "the cluster refused it without saying why"
	var unlimited []string
	for _, name := range slices.Sorted(maps.Keys(l.Allowances)) {
		if !l.Allowances[name].Units.Bounded {
			unlimited = append(unlimited, name)
		}
	}
	if len(unlimited) > 0 {
		// An executor from before it named the limits.
		reason += fmt.Sprintf(" (if its Sproozi is older than this one, a usage limit there may be why: this session has none for %s)",
			strings.Join(unlimited, ", "))
	}
	return session.RefusalReason(reason)
}
