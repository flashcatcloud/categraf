//go:build linux

package ethtool

import (
	"os"
	"path/filepath"
	"sync"

	"github.com/vishvananda/netns"

	"flashcat.cloud/categraf/pkg/logx"
)

type Command interface {
	Init() error
	DriverName(intf NamespacedInterface) (string, error)
	Interfaces(includeNamespaces bool) ([]NamespacedInterface, error)
	Stats(intf NamespacedInterface) (map[string]uint64, error)
	Get(intf NamespacedInterface) (map[string]uint64, error)
	Close()
}

type CommandEthtool struct {
	// mu guards namespaceGoroutines, which a gather extends, against Close.
	mu                  sync.Mutex
	closed              bool
	namespaceGoroutines map[string]*NamespaceGoroutine
}

func NewCommandEthtool() *CommandEthtool {
	return &CommandEthtool{}
}

func (c *CommandEthtool) Init() error {
	// Create the goroutine for the initial namespace
	initialNamespace, err := netns.Get()
	if err != nil {
		return err
	}
	namespaceGoroutine := &NamespaceGoroutine{
		name:   "",
		handle: initialNamespace,
	}
	if err := namespaceGoroutine.Start(); err != nil {
		logx.Errorf("Failed to start goroutine for the initial namespace: %v", err)
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.namespaceGoroutines = map[string]*NamespaceGoroutine{
		"": namespaceGoroutine,
	}
	return nil
}

// Close stops every namespace goroutine and releases its locked thread and
// ethtool socket. A gather still running gets errors instead of results.
func (c *CommandEthtool) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for _, n := range c.namespaceGoroutines {
		n.Stop()
	}
}

func (c *CommandEthtool) DriverName(intf NamespacedInterface) (driver string, err error) {
	return intf.Namespace.DriverName(intf)
}

func (c *CommandEthtool) Stats(intf NamespacedInterface) (stats map[string]uint64, err error) {
	return intf.Namespace.Stats(intf)
}

func (c *CommandEthtool) Get(intf NamespacedInterface) (stats map[string]uint64, err error) {
	return intf.Namespace.Get(intf)
}

func (c *CommandEthtool) Interfaces(includeNamespaces bool) ([]NamespacedInterface, error) {
	const namespaceDirectory = "/var/run/netns"

	initialNamespace, err := netns.Get()
	if err != nil {
		logx.Errorf("Could not get initial namespace: %v", err)
		return nil, err
	}
	defer initialNamespace.Close()

	// Gather the list of namespace names to from which to retrieve interfaces.
	initialNamespaceIsNamed := false
	var namespaceNames []string
	// Handles are only used to create namespaced goroutines. We don't prefill
	// with the handle for the initial namespace because we've already created
	// its goroutine in Init().
	handles := map[string]netns.NsHandle{}
	// Close the handles that no new namespace goroutine took over.
	defer func() {
		for _, h := range handles {
			_ = h.Close()
		}
	}()

	if includeNamespaces {
		namespaces, err := os.ReadDir(namespaceDirectory)
		if err != nil {
			logx.Warnf("Could not find namespace directory: %v", err)
		}

		// We'll always have at least the initial namespace, so add one to ensure
		// we have capacity for it.
		namespaceNames = make([]string, 0, len(namespaces)+1)
		for _, namespace := range namespaces {
			name := namespace.Name()
			namespaceNames = append(namespaceNames, name)

			handle, err := netns.GetFromPath(filepath.Join(namespaceDirectory, name))
			if err != nil {
				logx.Warnf("Could not get handle for namespace [%q]: [%s]", name, err.Error())
				continue
			}
			handles[name] = handle
			if handle.Equal(initialNamespace) {
				initialNamespaceIsNamed = true
			}
		}
	}

	// We don't want to gather interfaces from the same namespace twice, and
	// it's possible, though unlikely, that the initial namespace is also a
	// named interface.
	if !initialNamespaceIsNamed {
		namespaceNames = append(namespaceNames, "")
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, errNamespaceStopped
	}
	allInterfaces := make([]NamespacedInterface, 0)
	for _, namespace := range namespaceNames {
		if _, ok := c.namespaceGoroutines[namespace]; !ok {
			c.namespaceGoroutines[namespace] = &NamespaceGoroutine{
				name:   namespace,
				handle: handles[namespace],
			}
			if err := c.namespaceGoroutines[namespace].Start(); err != nil {
				logx.Errorf("Failed to start goroutine for namespace [%q]: [%s]", namespace, err.Error())
				delete(c.namespaceGoroutines, namespace)
				continue
			}
			delete(handles, namespace)
		}

		interfaces, err := c.namespaceGoroutines[namespace].Interfaces()
		if err != nil {
			logx.Warnf("Could not get interfaces from namespace [%q]: [%s]", namespace, err.Error())
			continue
		}
		allInterfaces = append(allInterfaces, interfaces...)
	}

	return allInterfaces, nil
}
