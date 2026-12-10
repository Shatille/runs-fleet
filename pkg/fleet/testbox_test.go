package fleet

import (
	"strings"
	"testing"

	"github.com/Shavakan/runs-fleet/pkg/config"
	"github.com/aws/aws-sdk-go-v2/aws"
)

func TestTestboxTag(t *testing.T) {
	id := strings.Repeat("a", 64)
	spec := LaunchSpec{RunID: 21, OriginalLabel: "runs-fleet=21/cpu=2/spot=false/testbox=" + id}
	m := Manager{config: &config.Config{}}
	found := false
	for _, tag := range m.buildTags(&spec) {
		if aws.ToString(tag.Key) == TestboxTag && aws.ToString(tag.Value) == id {
			found = true
		}
	}
	if !found {
		t.Fatal("missing testbox tag")
	}
	spec.RunID = 22
	if spec.testboxID() != "" {
		t.Fatal("mismatched run")
	}
}
