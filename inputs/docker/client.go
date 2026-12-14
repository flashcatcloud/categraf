package docker

import (
	"context"
	"crypto/tls"
	"net/http"
	"os"

	"flashcat.cloud/categraf/pkg/dockerx"
	"flashcat.cloud/categraf/pkg/netx"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/api/types/system"
	dockerClient "github.com/moby/moby/client"
)

var (
	defaultHeaders = map[string]string{"User-Agent": "engine-api-cli-1.0"}
)

type Client interface {
	Info(ctx context.Context) (system.Info, error)
	ContainerList(ctx context.Context, options dockerClient.ContainerListOptions) ([]container.Summary, error)
	ContainerStats(ctx context.Context, containerID string, stream bool) (dockerClient.ContainerStatsResult, error)
	ContainerInspect(ctx context.Context, containerID string) (container.InspectResponse, error)
	Ping(ctx context.Context) (dockerClient.PingResult, error)
	ServiceList(ctx context.Context, options dockerClient.ServiceListOptions) ([]swarm.Service, error)
	TaskList(ctx context.Context, options dockerClient.TaskListOptions) ([]swarm.Task, error)
	NodeList(ctx context.Context, options dockerClient.NodeListOptions) ([]swarm.Node, error)
	Close() error
}

// NewEnvClient creates a client from the DOCKER_* environment. The policy is
// captured in this client's private dialer.
func NewEnvClient(policy netx.FamilyPolicy) (Client, error) {
	opts, err := dockerx.Options(policy, os.Getenv(dockerClient.EnvOverrideHost))
	if err != nil {
		return nil, err
	}
	client, err := dockerClient.New(append([]dockerClient.Opt{dockerClient.FromEnv}, opts...)...)
	if err != nil {
		return nil, err
	}
	return &SocketClient{client}, nil
}

// NewClient creates a client for host. The policy is captured in this
// client's private dialer.
func NewClient(host string, tlsConfig *tls.Config, policy netx.FamilyPolicy) (Client, error) {
	transport := &http.Transport{}
	scheme := "http"

	if tlsConfig != nil {
		transport.TLSClientConfig = tlsConfig
		scheme = "https"
	}

	httpClient := &http.Client{Transport: transport}

	opts := []dockerClient.Opt{
		dockerClient.WithScheme(scheme),
		dockerClient.WithHTTPHeaders(defaultHeaders),
		dockerClient.WithHTTPClient(httpClient),
		dockerClient.WithHost(host),
	}
	family, err := dockerx.Options(policy, host)
	if err != nil {
		return nil, err
	}
	client, err := dockerClient.New(append(opts, family...)...)
	if err != nil {
		return nil, err
	}

	return &SocketClient{client}, nil
}

type SocketClient struct {
	client *dockerClient.Client
}

func (c *SocketClient) Info(ctx context.Context) (system.Info, error) {
	result, err := c.client.Info(ctx, dockerClient.InfoOptions{})
	return result.Info, err
}
func (c *SocketClient) Ping(ctx context.Context) (dockerClient.PingResult, error) {
	return c.client.Ping(ctx, dockerClient.PingOptions{NegotiateAPIVersion: true})
}
func (c *SocketClient) ContainerList(ctx context.Context, options dockerClient.ContainerListOptions) ([]container.Summary, error) {
	result, err := c.client.ContainerList(ctx, options)
	return result.Items, err
}
func (c *SocketClient) ContainerStats(ctx context.Context, containerID string, stream bool) (dockerClient.ContainerStatsResult, error) {
	// CPU usage is a delta between two samples, including in non-streaming mode.
	return c.client.ContainerStats(ctx, containerID, dockerClient.ContainerStatsOptions{Stream: stream, IncludePreviousSample: true})
}
func (c *SocketClient) ContainerInspect(ctx context.Context, containerID string) (container.InspectResponse, error) {
	result, err := c.client.ContainerInspect(ctx, containerID, dockerClient.ContainerInspectOptions{})
	return result.Container, err
}
func (c *SocketClient) ServiceList(ctx context.Context, options dockerClient.ServiceListOptions) ([]swarm.Service, error) {
	result, err := c.client.ServiceList(ctx, options)
	return result.Items, err
}
func (c *SocketClient) TaskList(ctx context.Context, options dockerClient.TaskListOptions) ([]swarm.Task, error) {
	result, err := c.client.TaskList(ctx, options)
	return result.Items, err
}
func (c *SocketClient) NodeList(ctx context.Context, options dockerClient.NodeListOptions) ([]swarm.Node, error) {
	result, err := c.client.NodeList(ctx, options)
	return result.Items, err
}
func (c *SocketClient) Close() error {
	return c.client.Close()
}
