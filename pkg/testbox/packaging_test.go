package testbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTestboxGuestDelivery(t *testing.T) {
	for file, expected := range map[string][]string{
		"docker/runner/Dockerfile":           {"./cmd/testbox", "COPY --from=builder /bin/runs-fleet-testbox"},
		"packer/provision-runs-fleet.sh":     {"docker cp ${CONTAINER_ID}:/usr/local/bin/runs-fleet-testbox", "/usr/local/bin/runs-fleet-testbox"},
		"packer/provision-validate-agent.sh": {"test -x /usr/local/bin/runs-fleet-testbox"},
		".github/workflows/testbox.yml":      {"persist-credentials: false", "Serve TestBox", "runs-fleet-testbox serve", "spot=false/testbox="},
		"deploy/terraform/testbox.tf":        {"interpolationType", "runuser -u ec2-user", "runs-fleet:testbox", "s3:PutObject", "ssm:resourceTag/runs-fleet:testbox-table"},
	} {
		t.Run(file, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join("../..", file))
			if err != nil {
				t.Fatal(err)
			}
			for _, part := range expected {
				if !strings.Contains(string(b), part) {
					t.Error("missing", part)
				}
			}
		})
	}
}
