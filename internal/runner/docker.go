package runner

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

const labelPrefix = "io.container-runner."

type Observed struct {
	ID      string
	Labels  map[string]string
	Runtime *Runtime
}
type OwnedResource struct {
	Kind, Name string
	Labels     map[string]string
}
type Logs struct {
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
}
type Engine interface {
	Health(context.Context) error
	Inspect(context.Context, string, string) (Observed, error)
	Inventory(context.Context, string) ([]OwnedResource, error)
	CreateNetwork(context.Context, string, map[string]string) (string, error)
	CreateVolume(context.Context, string, map[string]string) (string, error)
	CreateContainer(context.Context, string, ContainerInput, string, map[string]string, map[string]string) (string, error)
	Start(context.Context, string) error
	Stop(context.Context, string) error
	Remove(context.Context, string, string) error
	Logs(context.Context, string, int) (Logs, error)
}
type Docker struct{ Client *client.Client }

func NewDocker() (*Docker, error) {
	host := os.Getenv("DOCKER_HOST")
	if host == "" {
		host = "unix:///var/run/docker.sock"
	}
	endpoint, e := url.Parse(host)
	if e != nil || endpoint.Scheme != "unix" || endpoint.Host != "" || endpoint.User != nil || endpoint.Opaque != "" || !filepath.IsAbs(endpoint.Path) || strings.ContainsRune(endpoint.Path, 0) || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" {
		// Never include the rejected endpoint or parser error: either can contain
		// credentials supplied in the environment.
		return nil, fmt.Errorf("Docker configuration requires a local Unix socket (DOCKER_HOST=unix:///absolute/path.sock)")
	}
	c, e := client.New(client.WithHost(host), client.WithAPIVersionFromEnv())
	if e != nil {
		return nil, fmt.Errorf("invalid Docker client configuration; check DOCKER_API_VERSION")
	}
	return &Docker{c}, nil
}
func (d *Docker) Health(ctx context.Context) error {
	// Info checks the daemon rather than Ping's potentially cached headers.
	info, e := d.Client.Info(ctx, client.InfoOptions{})
	if e != nil {
		return e
	}
	if info.Info.OSType != "linux" {
		return fmt.Errorf("Docker Engine must run Linux")
	}
	return nil
}
func dockerError(e error) error {
	if errdefs.IsNotFound(e) {
		return ErrMissing
	}
	return e
}
func (d *Docker) Inspect(ctx context.Context, kind, name string) (Observed, error) {
	switch kind {
	case "network":
		r, e := d.Client.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
		if e != nil {
			return Observed{}, dockerError(e)
		}
		return Observed{ID: r.Network.ID, Labels: r.Network.Labels}, nil
	case "volume":
		r, e := d.Client.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
		if e != nil {
			return Observed{}, dockerError(e)
		}
		return Observed{ID: r.Volume.Name, Labels: r.Volume.Labels}, nil
	case "container":
		r, e := d.Client.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
		if e != nil {
			return Observed{}, dockerError(e)
		}
		c := r.Container
		if c.Config == nil || c.State == nil {
			return Observed{}, fmt.Errorf("incomplete Docker inspection")
		}
		return Observed{ID: c.ID, Labels: c.Config.Labels, Runtime: &Runtime{Status: string(c.State.Status), Running: c.State.Running, ExitCode: c.State.ExitCode}}, nil
	}
	return Observed{}, fmt.Errorf("invalid resource kind")
}
func (d *Docker) Inventory(ctx context.Context, instance string) ([]OwnedResource, error) {
	f := client.Filters{}.Add("label", labelPrefix+"instance="+instance)
	out := []OwnedResource{}
	cs, e := d.Client.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: f})
	if e != nil {
		return nil, e
	}
	for _, c := range cs.Items {
		for _, n := range c.Names {
			out = append(out, OwnedResource{"container", strings.TrimPrefix(n, "/"), c.Labels})
			break
		}
	}
	vs, e := d.Client.VolumeList(ctx, client.VolumeListOptions{Filters: f})
	if e != nil {
		return nil, e
	}
	if len(vs.Warnings) != 0 {
		// Docker may return a partial volume list with warnings. It cannot prove
		// absence for reconciliation or retention; never expose warning contents.
		return nil, fmt.Errorf("Docker volume inventory is incomplete")
	}
	for _, v := range vs.Items {
		out = append(out, OwnedResource{"volume", v.Name, v.Labels})
	}
	ns, e := d.Client.NetworkList(ctx, client.NetworkListOptions{Filters: f})
	if e != nil {
		return nil, e
	}
	for _, n := range ns.Items {
		out = append(out, OwnedResource{"network", n.Name, n.Labels})
	}
	return out, nil
}
func (d *Docker) CreateNetwork(ctx context.Context, name string, labels map[string]string) (string, error) {
	r, e := d.Client.NetworkCreate(ctx, name, client.NetworkCreateOptions{Driver: "bridge", Labels: labels})
	return r.ID, e
}
func (d *Docker) CreateVolume(ctx context.Context, name string, labels map[string]string) (string, error) {
	r, e := d.Client.VolumeCreate(ctx, client.VolumeCreateOptions{Name: name, Driver: "local", Labels: labels})
	return r.Volume.Name, e
}
func (d *Docker) CreateContainer(ctx context.Context, name string, in ContainerInput, netName string, volumes, labels map[string]string) (string, error) {
	image, e := d.Client.ImageInspect(ctx, in.Image)
	if e != nil {
		if errdefs.IsNotFound(e) {
			return "", fail(422, "image_not_found", "Image must already exist in the local Docker Engine.")
		}
		return "", e
	}
	targets := map[string]bool{}
	for _, v := range in.Volumes {
		targets[v.Target] = true
	}
	if image.Config != nil {
		for target := range image.Config.Volumes {
			if !targets[target] {
				return "", fail(422, "unmanaged_image_volume", "Every image-declared volume must be mapped to a Job volume.")
			}
		}
	}
	config := &container.Config{Image: image.ID, Cmd: in.Command, Entrypoint: in.Entrypoint, Labels: labels, ExposedPorts: network.PortSet{}}
	for k, v := range in.Env {
		config.Env = append(config.Env, k+"="+v)
	}
	host := &container.HostConfig{NetworkMode: container.NetworkMode(netName), RestartPolicy: container.RestartPolicy{Name: "no"}, PortBindings: network.PortMap{}}
	for _, v := range in.Volumes {
		host.Mounts = append(host.Mounts, mount.Mount{Type: mount.TypeVolume, Source: volumes[v.Name], Target: v.Target, ReadOnly: v.ReadOnly, VolumeOptions: &mount.VolumeOptions{NoCopy: true}})
	}
	for _, p := range in.Ports {
		port := network.MustParsePort(strconv.Itoa(p.ContainerPort) + "/tcp")
		config.ExposedPorts[port] = struct{}{}
		host.PortBindings[port] = []network.PortBinding{{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: strconv.Itoa(p.HostPort)}}
	}
	r, e := d.Client.ContainerCreate(ctx, client.ContainerCreateOptions{Name: name, Config: config, HostConfig: host, NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{netName: {Aliases: []string{in.Name}}}}})
	return r.ID, e
}
func (d *Docker) Start(ctx context.Context, id string) error {
	_, e := d.Client.ContainerStart(ctx, id, client.ContainerStartOptions{})
	return dockerError(e)
}
func (d *Docker) Stop(ctx context.Context, id string) error {
	timeout := 10
	_, e := d.Client.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &timeout})
	return dockerError(e)
}
func (d *Docker) Remove(ctx context.Context, kind, id string) error {
	var e error
	switch kind {
	case "container":
		_, e = d.Client.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true})
	case "volume":
		_, e = d.Client.VolumeRemove(ctx, id, client.VolumeRemoveOptions{})
	case "network":
		_, e = d.Client.NetworkRemove(ctx, id, client.NetworkRemoveOptions{})
	default:
		return fmt.Errorf("invalid resource kind")
	}
	if errdefs.IsNotFound(e) {
		return nil
	}
	return e
}

const maxLogBytes = 1024 * 1024

func (d *Docker) Logs(ctx context.Context, id string, tail int) (Logs, error) {
	r, e := d.Client.ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: strconv.Itoa(tail)})
	if e != nil {
		return Logs{}, e
	}
	defer r.Close()
	return readLogs(r, maxLogBytes)
}

// Decode without allocating a Docker-supplied frame length. Output is bounded
// across both streams; logs intentionally do not hold the mutation lock.
func readLogs(r io.Reader, limit int) (Logs, error) {
	out := Logs{}
	var stdout, stderr strings.Builder
	for {
		var h [8]byte
		_, e := io.ReadFull(r, h[:])
		if errors.Is(e, io.EOF) {
			break
		}
		if e != nil {
			return out, e
		}
		if h[0] != 1 && h[0] != 2 {
			return out, fmt.Errorf("unsupported log frame")
		}
		if h[1] != 0 || h[2] != 0 || h[3] != 0 {
			return out, fmt.Errorf("invalid log frame")
		}
		n := int64(binary.BigEndian.Uint32(h[4:]))
		remaining := int64(limit - stdout.Len() - stderr.Len())
		take := n
		if take > remaining {
			take = remaining
			out.Truncated = true
		}
		w := &stdout
		if h[0] == 2 {
			w = &stderr
		}
		if _, e = io.CopyN(w, r, take); e != nil {
			return out, e
		}
		if out.Truncated {
			break
		}
	}
	out.Stdout = stdout.String()
	out.Stderr = stderr.String()
	return out, nil
}
