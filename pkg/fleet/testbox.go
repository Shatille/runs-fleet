package fleet

import (
	"fmt"
	"regexp"
	"strings"
)

// TestboxTag associates an EC2 instance with its owning reservation.
const TestboxTag = "runs-fleet:testbox"

var validTestboxID = regexp.MustCompile("^[0-9a-f]{64}$")

var reservedTestboxLabel = regexp.MustCompile("(?i)^runs-fleet=[0-9]+/cpu=2/spot=false/testbox=[0-9a-f]{64}$")

// ReservedTestboxLabel identifies labels issued exclusively by the TestBox reconciler.
func ReservedTestboxLabel(label string) bool { return reservedTestboxLabel.MatchString(label) }

// TestboxLabel produces the cold, on-demand label unique to a workflow run.
func TestboxLabel(run int64, id string) string {
	return fmt.Sprintf("runs-fleet=%d/cpu=2/spot=false/testbox=%s", run, id)
}
func (s LaunchSpec) testboxID() string {
	return TestboxID(s.RunID, s.OriginalLabel)
}

// TestboxID recognizes only the complete reserved label for the supplied run.
func TestboxID(run int64, label string) string {
	prefix := TestboxLabel(run, "")
	id, ok := strings.CutPrefix(label, prefix)
	if !ok || !validTestboxID.MatchString(id) {
		return ""
	}
	return id
}
