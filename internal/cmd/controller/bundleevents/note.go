package bundleevents

import (
	"fmt"
	"sort"
	"strings"

	"github.com/rancher/fleet/internal/cmd/controller/summary"
	fleet "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
)

const (
	// noteMaxLength stays below the 1kB limit the API enforces on an event's note.
	noteMaxLength = 1000

	// messageMaxLength bounds a single cause, so that one long Helm error
	// cannot take up the whole note.
	messageMaxLength = 200

	// statusHint points at the bundle status, which lists more causes than
	// fit into a note.
	statusHint = "see status.summary.nonReadyResources"

	// moreCausesFormat ends a note whose causes do not all fit, with how many
	// were left out and where to find them.
	moreCausesFormat = " (+%d more, " + statusHint + ")"

	// ellipsis marks a truncated text.
	ellipsis = "..."
)

// failureCounts returns the number of bundle deployments which failed to deploy
// or are deployed but not ready, together with the state to report for them.
// Transient states, like Pending or WaitApplied, are not failures: they are
// reported once they either settle or turn into a failure.
func failureCounts(s fleet.BundleSummary) (int, fleet.BundleState) {
	switch {
	case s.ErrApplied > 0:
		// ErrApplied outranks NotReady, see fleet.StateRank.
		return s.ErrApplied + s.NotReady, fleet.ErrApplied
	case s.NotReady > 0:
		return s.NotReady, fleet.NotReady
	}

	return 0, fleet.Ready
}

// isFailure reports whether a state is one this package reports as a failure.
func isFailure(state fleet.BundleState) bool {
	return state == fleet.ErrApplied || state == fleet.NotReady
}

// recovered reports whether every bundle deployment of a bundle is ready. A
// bundle without targets has no deployments to report as recovered.
func recovered(s fleet.BundleSummary) bool {
	return s.DesiredReady > 0 && summary.IsReady(s)
}

// bundleFailureReason is the reason to report for a bundle in a failure state.
func bundleFailureReason(state fleet.BundleState) string {
	if state == fleet.NotReady {
		return ReasonBundleNotReady
	}

	return ReasonBundleDeployFailed
}

// deploymentFailureReason is the reason to report for a single bundle
// deployment in a failure state.
func deploymentFailureReason(state fleet.BundleState) string {
	if state == fleet.NotReady {
		return ReasonBundleDeploymentNotReady
	}

	return ReasonBundleDeploymentFailed
}

// failureFingerprint describes the failures of a summary: how many deployments
// are affected, the reason to report them under, and a fingerprint which
// changes whenever the failures are worth reporting again.
func failureFingerprint(s fleet.BundleSummary) (int, string, fingerprint) {
	failing, state := failureCounts(s)
	if failing == 0 {
		return 0, "", fingerprint{}
	}

	reason := bundleFailureReason(state)

	return failing, reason, fingerprintOf("failing", reason, magnitude(failing), causeKeys(s))
}

// failureCauses returns the failing entries of the summary's non-ready
// resources. The summary stores at most 10 of them.
func failureCauses(s fleet.BundleSummary) []fleet.NonReadyResource {
	causes := make([]fleet.NonReadyResource, 0, len(s.NonReadyResources))
	for _, r := range s.NonReadyResources {
		if isFailure(r.State) {
			causes = append(causes, r)
		}
	}

	return causes
}

// causeMessage returns the reason to report for a failing resource. A bundle
// deployment's own message is used where it has one, but a NotReady deployment
// usually carries none: its reason sits in the per-resource statuses instead,
// the same ones the bundle status surfaces (see summary.ReadyMessage). Falling
// back to those keeps a BundleNotReady event from naming an empty cause.
func causeMessage(c fleet.NonReadyResource) string {
	if c.Message != "" {
		return c.Message
	}

	details := make([]string, 0, len(c.NonReadyStatus)+len(c.ModifiedStatus))
	for _, s := range c.NonReadyStatus {
		details = append(details, s.String())
	}
	for _, s := range c.ModifiedStatus {
		details = append(details, s.String())
	}

	return strings.Join(details, ", ")
}

// causeKeys returns the distinct state and message pairs of the failing
// resources, sorted, so that the same set of causes always produces the same
// keys. The message is the one the note reports (see causeMessage), so that a
// change in a resource's status is reported again even when the bundle
// deployment carries no message of its own. Cluster names are deliberately
// left out: the same failure on more clusters is not a new cause and must not
// produce another event.
func causeKeys(s fleet.BundleSummary) []string {
	seen := make(map[string]struct{})
	keys := make([]string, 0, len(s.NonReadyResources))

	for _, c := range failureCauses(s) {
		key := string(c.State) + "|" + causeMessage(c)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	sort.Strings(keys)

	return keys
}

// magnitude buckets a number of failures, so that a deployment failing on one
// more cluster does not warrant another event, while an order of magnitude
// more, or fewer, failures does.
func magnitude(n int) string {
	switch {
	case n <= 1:
		return "1"
	case n <= 5:
		return "2-5"
	case n <= 20:
		return "6-20"
	case n <= 100:
		return "21-100"
	case n <= 1000:
		return "101-1000"
	}

	return "1000+"
}

// failureNote describes how many bundle deployments are failing and why, for up
// to maxCauses distinct clusters. Causes which do not fit are represented by a
// count and a pointer to the bundle status, which holds more of them.
func failureNote(s fleet.BundleSummary, maxCauses int) string {
	failing, _ := failureCounts(s)

	var b strings.Builder
	fmt.Fprintf(&b, "%d/%d bundle deployments failing", failing, s.DesiredReady)
	if s.ErrApplied > 0 && s.NotReady > 0 {
		fmt.Fprintf(&b, " (errApplied %d, notReady %d)", s.ErrApplied, s.NotReady)
	}
	b.WriteString(".")

	causes := failureCauses(s)

	// Leave room for the ending, which is more useful than one more cause. No
	// more causes can be left out than there are, so this fits any count.
	budget := noteMaxLength - len(fmt.Sprintf(moreCausesFormat, len(causes)))
	written := 0
	for _, c := range causes {
		if written >= maxCauses {
			break
		}

		message := truncate(causeMessage(c), messageMaxLength)
		var cause string
		if message == "" {
			// Nothing to report beyond the state, so leave out the empty
			// trailing field rather than writing "name: NotReady: ;".
			cause = fmt.Sprintf(" %s: %s;", c.Name, c.State)
		} else {
			cause = fmt.Sprintf(" %s: %s: %s;", c.Name, c.State, message)
		}
		if b.Len()+len(cause) > budget {
			break
		}

		b.WriteString(cause)
		written++
	}

	// The hint counts the causes left in the status, not the failing
	// deployments: the summary records at most 10 causes for any number of
	// them, so counting deployments would point at causes which are not
	// there. How many deployments are failing is already in the first
	// sentence.
	if remaining := len(causes) - written; remaining > 0 {
		fmt.Fprintf(&b, moreCausesFormat, remaining)
	}

	return truncate(b.String(), noteMaxLength)
}

// readyNote describes a bundle whose deployments are all ready again.
func readyNote(s fleet.BundleSummary) string {
	return fmt.Sprintf("%d/%d bundle deployments ready", s.Ready, s.DesiredReady)
}

// deploymentNote describes the state of a single bundle deployment.
func deploymentNote(bundle string, state fleet.BundleState, message string) string {
	if bundle == "" {
		bundle = "unknown"
	}
	if message == "" {
		return fmt.Sprintf("bundle %s: %s", bundle, state)
	}

	return truncate(fmt.Sprintf("bundle %s: %s: %s", bundle, state, message), noteMaxLength)
}

// truncate shortens s to max bytes, without cutting a rune in half.
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= len(ellipsis) {
		return strings.ToValidUTF8(s[:max], "")
	}

	return strings.ToValidUTF8(s[:max-len(ellipsis)], "") + ellipsis
}
