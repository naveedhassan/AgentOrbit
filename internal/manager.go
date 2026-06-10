package internal

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type Manager struct {
	image                string
	network              string
	dataRoot             string
	artifactsVol         string
	templatesDir         string
	sharedTemplatesDir   string
	sharedTemplatesVol   string
	apiKey               string
	llmProxyBaseURL      string
	baseURL              string
	orchestratorBaseURL  string
}

func NewManager(image, network, dataRoot, artifactsVol, templatesDir, sharedTemplatesDir, sharedTemplatesVol, llmProxyBaseURL, baseURL, orchestratorBaseURL string) *Manager {
	return &Manager{
		image:               image,
		network:             network,
		dataRoot:            dataRoot,
		artifactsVol:        artifactsVol,
		templatesDir:        templatesDir,
		sharedTemplatesDir:  sharedTemplatesDir,
		sharedTemplatesVol:  sharedTemplatesVol,
		apiKey:              os.Getenv("OPENROUTER_API_KEY"),
		llmProxyBaseURL:     llmProxyBaseURL,
		baseURL:             baseURL,
		orchestratorBaseURL: orchestratorBaseURL,
	}
}

func (m *Manager) CreateContainer(name, sandboxPassword, execID, templateID string, dataSources []string) (containerID string, containerIP string, err error) {
	if m.ContainerExists(name) {
		m.ForceRemoveContainer(name)
	}
	env := []string{
		"OPENROUTER_API_KEY=" + m.apiKey,
		"OPENROUTER_BASE_URL=" + m.baseURL,
		"OPENCODE_SERVER_PASSWORD=" + sandboxPassword,
		"TEMPLATE_ID=" + templateID,
	}
	if m.llmProxyBaseURL != "" {
		env = append(env, "LLM_PROXY_BASE_URL="+m.llmProxyBaseURL)
	}
	if m.orchestratorBaseURL != "" {
		env = append(env, "ORCHESTRATOR_BASE_URL="+m.orchestratorBaseURL)
	}
	volumes := []string{}
	for _, ds := range dataSources {
		switch ds {
		case "/home/agent/knowledge-base":
			volumes = append(volumes, "kb:/home/agent/knowledge-base:ro")
		}
	}
	if m.sharedTemplatesVol != "" {
		volumes = append(volumes, m.sharedTemplatesVol+":/home/agent/.templates:ro")
	}

	args := []string{"run", "-d", "--name", name, "--network", m.network, "--restart", "no"}
	for _, e := range env {
		args = append(args, "-e", e)
	}
	for _, v := range volumes {
		args = append(args, "-v", v)
	}
	// Pre-create the per-execution subdirectory — volume-subpath requires it to exist.
	if err := os.MkdirAll(filepath.Join(m.dataRoot, "artifacts", execID), 0755); err != nil {
		return "", "", fmt.Errorf("create artifact dir: %w", err)
	}
	args = append(args, "--mount",
		fmt.Sprintf("type=volume,source=%s,target=/home/agent/output,volume-subpath=%s", m.artifactsVol, execID))
	args = append(args, m.image)

	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		return "", "", fmt.Errorf("docker run: %s: %w", strings.TrimSpace(string(out)), err)
	}
	containerID = strings.TrimSpace(string(out))

	ip, ipErr := m.GetContainerIP(containerID)
	if ipErr == nil && ip != "" {
		containerIP = ip
	}

	return containerID, containerIP, nil
}

func (m *Manager) GetContainerIP(containerID string) (string, error) {
	// Use index to safely handle network names containing hyphens or other
	// characters that are invalid in Go template dot-notation identifiers.
	format := `{{(index .NetworkSettings.Networks "` + m.network + `").IPAddress}}`
	out, err := exec.Command("docker", "inspect", "--format", format, containerID).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("docker inspect IP: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return strings.TrimSpace(string(out)), nil
}

func (m *Manager) StopContainer(id string) error {
	out, err := exec.Command("docker", "stop", "--time", "10", id).CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker stop: %s: %w", strings.TrimSpace(string(out)), err)
	}
	exec.Command("docker", "rm", "-f", id).Run()
	return nil
}

func (m *Manager) ForceRemoveContainer(id string) error {
	out, err := exec.Command("docker", "rm", "-f", id).CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker rm: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

func (m *Manager) IsRunning(id string) bool {
	out, err := exec.Command("docker", "inspect", "--format", "{{.State.Running}}", id).CombinedOutput()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "true"
}

type DockerContainer struct {
	Name   string
	Status string // "running", "paused", "exited", etc.
}

// ListContainers returns all containers whose names start with any of the given prefixes.
func (m *Manager) ListContainers(prefixes ...string) ([]DockerContainer, error) {
	out, err := exec.Command("docker", "ps", "-a", "--format", "{{.Names}}\t{{.Status}}").Output()
	if err != nil {
		return nil, fmt.Errorf("docker ps: %w", err)
	}
	var result []DockerContainer
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			continue
		}
		name, rawStatus := parts[0], strings.ToLower(parts[1])
		matched := false
		for _, p := range prefixes {
			if strings.HasPrefix(name, p) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		status := "exited"
		switch {
		case strings.HasPrefix(rawStatus, "up") && strings.Contains(rawStatus, "paused"):
			status = "paused"
		case strings.HasPrefix(rawStatus, "up"):
			status = "running"
		}
		result = append(result, DockerContainer{Name: name, Status: status})
	}
	return result, nil
}

func (m *Manager) ContainerExists(id string) bool {
	out, err := exec.Command("docker", "inspect", "--format", "{{.ID}}", id).CombinedOutput()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) != ""
}

func (m *Manager) CreateContainerSuspended(name, sandboxPassword, execID, templateID string, dataSources []string) (containerID string, containerIP string, err error) {
	if m.ContainerExists(name) {
		m.ForceRemoveContainer(name)
	}
	env := []string{
		"OPENROUTER_API_KEY=" + m.apiKey,
		"OPENROUTER_BASE_URL=" + m.baseURL,
		"OPENCODE_SERVER_PASSWORD=" + sandboxPassword,
		"TEMPLATE_ID=" + templateID,
	}
	if m.llmProxyBaseURL != "" {
		env = append(env, "LLM_PROXY_BASE_URL="+m.llmProxyBaseURL)
	}
	if m.orchestratorBaseURL != "" {
		env = append(env, "ORCHESTRATOR_BASE_URL="+m.orchestratorBaseURL)
	}
	volumes := []string{}
	for _, ds := range dataSources {
		switch ds {
		case "/home/agent/knowledge-base":
			volumes = append(volumes, "kb:/home/agent/knowledge-base:ro")
		}
	}
	if m.sharedTemplatesVol != "" {
		volumes = append(volumes, m.sharedTemplatesVol+":/home/agent/.templates:ro")
	}

	args := []string{"run", "-d", "--name", name, "--network", m.network, "--restart", "no"}
	for _, e := range env {
		args = append(args, "-e", e)
	}
	for _, v := range volumes {
		args = append(args, "-v", v)
	}
	if err := os.MkdirAll(filepath.Join(m.dataRoot, "artifacts", execID), 0755); err != nil {
		return "", "", fmt.Errorf("create artifact dir: %w", err)
	}
	args = append(args, "--mount",
		fmt.Sprintf("type=volume,source=%s,target=/home/agent/output,volume-subpath=%s", m.artifactsVol, execID))
	args = append(args, m.image, "sleep", "infinity")

	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		return "", "", fmt.Errorf("docker run: %s: %w", strings.TrimSpace(string(out)), err)
	}
	containerID = strings.TrimSpace(string(out))

	ip, ipErr := m.GetContainerIP(containerID)
	if ipErr == nil && ip != "" {
		containerIP = ip
	}

	return containerID, containerIP, nil
}

func (m *Manager) InitSharedTemplates() {
	entries, err := os.ReadDir(m.templatesDir)
	if err != nil {
		log.Printf("init shared templates: read %s: %v", m.templatesDir, err)
		return
	}
	var count int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		src := filepath.Join(m.templatesDir, e.Name())
		dst := filepath.Join(m.sharedTemplatesDir, e.Name())
		filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(src, path)
			target := filepath.Join(dst, rel)
			if info.IsDir() {
				os.MkdirAll(target, 0755)
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				log.Printf("init shared templates: read %s: %v", path, err)
				return nil
			}
			os.WriteFile(target, data, 0644)
			count++
			return nil
		})
	}
	log.Printf("init shared templates: copied %d files across %d templates to %s", count, len(entries), m.sharedTemplatesDir)
}

func (m *Manager) PauseContainer(id string) error {
	out, err := exec.Command("docker", "pause", id).CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker pause: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

func (m *Manager) UnpauseContainer(id string) error {
	out, err := exec.Command("docker", "unpause", id).CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker unpause: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

func (m *Manager) BuildImage(tag, dockerfileDir string) error {
	var buf bytes.Buffer
	cmd := exec.Command("docker", "build", "-t", tag, dockerfileDir)
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker build: %s: %w", strings.TrimSpace(buf.String()), err)
	}
	return nil
}
