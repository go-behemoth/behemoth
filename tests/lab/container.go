package lab

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"

	"github.com/go-behemoth/behemoth/tests/testutils"
)

// replicaImage is the image that a replica's container starts from. The test
// binary is mounted into it, so the image needs only the C library, which the
// SQLite driver uses.
const replicaImage = "gcr.io/distroless/base-debian13:nonroot"

// variableImage is the variable that names another image. Use it when the C
// library in replicaImage is too old for the binary.
const variableImage = "BEHEMOTH_TEST_REPLICA_IMAGE"

// dockerLimit is how long a docker command may take.
const dockerLimit = 30 * time.Second

// limits are the resources of a replica's container.
type limits struct {
	memory int // in MiB
	cpus   int // 0 for every processor of the machine
}

// place is where the replicas of a run are. The zero value has them as
// processes of this machine, without a gateway.
type place struct {
	network string // the Docker network of the replicas' containers and the gateway, or empty without either
	machine string // the address of this machine in that network
	subnet  string // the addresses of that network, in CIDR form
	image   string // of the replicas' containers, or empty for processes
	limits  limits
	folder  string // the folder of a SQLite database, or empty
}

// host returns the address where the replicas reach the lab: the proxies and the
// fake services listen there. Replicas that are processes listen there too.
func (p place) host() string {
	if p.network == "" {
		return "127.0.0.1"
	}
	return p.machine
}

// newPlace returns the place of the replicas of components, on the database at
// dsn. For containers and for a gateway, it creates a network that the test's
// end removes.
//
// The network is an internal one. Its containers reach each other and this
// machine, and nothing else. This machine has an address in it only when Docker
// Engine runs here, and not in the virtual machine of Docker Desktop.
func newPlace(t testing.TB, components combination, dsn string) (place, error) {
	t.Helper()
	if components.in != inContainer && components.gateway == gatewayNone {
		return place{}, nil
	}
	var p place
	if components.in == inContainer {
		p.image, p.limits = testutils.PulledImage(t, t.Context(), testutils.Image(variableImage, replicaImage)), components.limits
		if file, ok := strings.CutPrefix(dsn, "file:"); ok {
			file, _, _ = strings.Cut(file, "?")
			p.folder = filepath.Dir(file)
		}
	}
	created, err := network.New(t.Context(), network.WithInternal())
	if err != nil {
		return place{}, err
	}
	t.Cleanup(func() { _ = created.Remove(context.Background()) })
	p.network = created.Name
	settings, err := docker("network", "inspect", "--format", "{{with index .IPAM.Config 0}}{{.Gateway}} {{.Subnet}}{{end}}", p.network)
	if err != nil {
		return place{}, err
	}
	p.machine, p.subnet, _ = strings.Cut(settings, " ")
	if _, addresses, err := net.ParseCIDR(p.subnet); err != nil || addresses.Contains(net.ParseIP(clientAddress(1))) {
		return place{}, fmt.Errorf("the Docker network has the addresses %q, and the lab's clients need those from %s", p.subnet, clientAddress(1))
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(p.machine, "0"))
	if err != nil {
		return place{}, fmt.Errorf("replicas in containers and a gateway need Docker Engine on this machine, which Docker Desktop is not: %w", err)
	}
	return p, listener.Close()
}

// command returns the command that runs a replica: this binary, or a container
// called name that runs it. The binary, its settings, and its input and output
// are the same in both.
//
// The container has the limits of the place, a read-only file system, no
// privileges, and the user of the test, who owns the files that are mounted.
// Go's memory limit is 90% of the container's, as behemothd sets it. Go doesn't
// take one from the container.
func (p place) command(name string) (*exec.Cmd, error) {
	binary, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if p.image == "" {
		return exec.Command(binary), nil
	}
	args := []string{
		"run", "--interactive", "--name", name, "--network", p.network,
		"--read-only", "--tmpfs", "/tmp", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--memory", strconv.Itoa(p.limits.memory) + "m", "--memory-swap", strconv.Itoa(p.limits.memory) + "m",
		"--env", replicaVariable, "--env", fmt.Sprintf("GOMEMLIMIT=%dMiB", p.limits.memory*9/10), "--env", "GOCOVERDIR=/tmp",
		"--volume", binary + ":/replica:ro",
	}
	if p.limits.cpus > 0 {
		args = append(args, "--cpus", strconv.Itoa(p.limits.cpus))
	}
	if p.folder != "" {
		args = append(args, "--volume", p.folder+":"+p.folder)
	}
	// With these labels, Ryuk removes the container if this process can't.
	labels := testcontainers.GenericLabels()
	for key, value := range labels {
		args = append(args, "--label", key+"="+value)
	}
	return exec.Command("docker", slices.Concat(args, []string{p.image, "/replica"})...), nil
}

// docker runs a docker command, and returns its output.
func docker(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dockerLimit)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", strings.Join(args, " "), err, text)
	}
	return text, nil
}
