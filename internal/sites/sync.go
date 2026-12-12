package sites

import (
	"errors"
	"io"
	"strings"
)

func (m *Manager) removeSyncNetwork(root record) error {
	name := root.SyncNetwork
	env := m.environment(root, Request{})
	out := &boundedOutput{limit: 4096}
	if err := m.runner.Run(m.ctx, m.engine, []string{"network", "ls", "--filter", "name=^" + name + "$", "--format", "{{.Name}}"}, env, out); err != nil {
		return err
	}
	if strings.TrimSpace(out.buffer.String()) == "" {
		return nil
	}
	if strings.TrimSpace(out.buffer.String()) != name {
		return errors.New("ambiguous sync network")
	}
	out = &boundedOutput{limit: 4096}
	if err := m.runner.Run(m.ctx, m.engine, []string{"network", "inspect", "--format", `{{index .Labels "aeris.site.group"}}`, name}, env, out); err != nil {
		return err
	}
	if strings.TrimSpace(out.buffer.String()) != root.Project {
		return errors.New("sync network does not belong to this group")
	}
	return m.runner.Run(m.ctx, m.engine, []string{"network", "rm", name}, env, io.Discard)
}
