package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestBackendDockerfileUsesAppWorkdirAtRuntime(t *testing.T) {
	content := readProjectFile(t, "docker", "backend.Dockerfile")
	parts := strings.Split(content, "FROM alpine:latest")
	if len(parts) != 2 {
		t.Fatalf("expected runtime stage in backend Dockerfile")
	}

	runtimeStage := parts[1]
	if !strings.Contains(runtimeStage, "WORKDIR /app") {
		t.Fatalf("expected runtime stage to use /app as working directory, got:\n%s", runtimeStage)
	}
	if strings.Contains(runtimeStage, "WORKDIR /root/") {
		t.Fatalf("runtime stage must not write persistent data under /root, got:\n%s", runtimeStage)
	}
}

func TestComposeBackendUsesMountedAppDataPaths(t *testing.T) {
	assertComposeHasPersistentPaths(t, "docker-compose.yml", []string{
		"UPLOAD_DIR: /app/data/uploads",
		"STATE_FILE: /app/data/app-state.json",
		"CHAT_HISTORY_FILE: /app/data/chat-history.db",
	})
}

func TestAppComposeBackendUsesMountedAppDataPaths(t *testing.T) {
	assertComposeHasPersistentPaths(t, "docker-compose.app.yml", []string{
		"UPLOAD_DIR: /app/data/uploads",
		"STATE_FILE: /app/data/app-state.json",
		"CHAT_HISTORY_FILE: /app/data/chat-history.db",
	})
}

func TestProdComposeBackendUsesMountedAppDataPaths(t *testing.T) {
	assertComposeHasPersistentPaths(t, "docker-compose.prod.yml", []string{
		"UPLOAD_DIR=/app/data/uploads",
		"STATE_FILE=/app/data/app-state.json",
		"CHAT_HISTORY_FILE=/app/data/chat-history.db",
	})
}

func TestDockerDefaultsUseConsistentQdrantVectorSize(t *testing.T) {
	expected := []struct {
		file string
		text string
	}{
		{file: "docker-compose.yml", text: `QDRANT_VECTOR_SIZE: "${QDRANT_VECTOR_SIZE:-768}"`},
		{file: "docker-compose.app.yml", text: `QDRANT_VECTOR_SIZE: "${QDRANT_VECTOR_SIZE:-768}"`},
		{file: "docker-compose.prod.yml", text: `QDRANT_VECTOR_SIZE=${QDRANT_VECTOR_SIZE:-768}`},
		{file: ".env.example", text: "QDRANT_VECTOR_SIZE=768"},
	}
	for _, item := range expected {
		content := readProjectFile(t, item.file)
		if !strings.Contains(content, item.text) {
			t.Fatalf("%s missing consistent Qdrant vector size default %q", item.file, item.text)
		}
	}

	t.Setenv("QDRANT_VECTOR_SIZE", "")
	if got := LoadServerConfig().QdrantVectorSize; got != 768 {
		t.Fatalf("expected default LoadServerConfig().QdrantVectorSize to be 768, got %d", got)
	}

	t.Setenv("QDRANT_VECTOR_SIZE", "1024")
	if got := LoadServerConfig().QdrantVectorSize; got != 1024 {
		t.Fatalf("expected explicit QDRANT_VECTOR_SIZE override 1024, got %d", got)
	}
}

// TestComposeQdrantStorageUsesNamedVolume 防止 Qdrant 数据回到宿主目录挂载：
// Docker Desktop for Windows 的宿主目录经 9p 挂载，Qdrant 的 mmap 向量文件在重启后会读回全零。
func TestComposeQdrantStorageUsesNamedVolume(t *testing.T) {
	for _, name := range []string{"docker-compose.yml", "docker-compose.app.yml", "docker-compose.qdrant.yml", "docker-compose.prod.yml"} {
		content := readProjectFile(t, name)
		if !strings.Contains(content, "- qdrant_storage:/qdrant/storage") {
			t.Fatalf("%s must mount the qdrant_storage named volume at /qdrant/storage", name)
		}
		if strings.Contains(content, "./qdrant_storage:/qdrant/storage") {
			t.Fatalf("%s must not bind-mount a host directory as Qdrant storage", name)
		}
		if !strings.Contains(content, "\nvolumes:\n") || !strings.Contains(content, "\n  qdrant_storage:") {
			t.Fatalf("%s must declare the qdrant_storage named volume", name)
		}
	}
}

func TestComposeIncludesBundledOllamaStack(t *testing.T) {
	assertComposeHasOllamaStack(t, "docker-compose.yml", []string{
		"ollama:",
		"./ollama_storage:/root/.ollama",
		"OLLAMA_BASE_URL: ${OLLAMA_BASE_URL:-http://ollama:11434}",
		"ollama:\n        condition: service_started",
	}, []string{
		"test: [\"CMD\", \"ollama\", \"list\"]",
		"ollama-init:",
		`"http://ollama:11434/api/tags"`,
		`"name":"qwen3.5:0.8b"`,
		`"name":"nomic-embed-text"`,
	})
}

func TestAppComposeIncludesBundledOllamaStack(t *testing.T) {
	assertComposeHasOllamaStack(t, "docker-compose.app.yml", []string{
		"ollama:",
		"./ollama_storage:/root/.ollama",
		"OLLAMA_BASE_URL: ${OLLAMA_BASE_URL:-http://ollama:11434}",
		"ollama:\n        condition: service_started",
	}, []string{
		"test: [\"CMD\", \"ollama\", \"list\"]",
		"ollama-init:",
		`"http://ollama:11434/api/tags"`,
		`"name":"qwen3.5:0.8b"`,
		`"name":"nomic-embed-text"`,
	})
}

func TestProdComposeIncludesBundledOllamaStack(t *testing.T) {
	assertComposeHasOllamaStack(t, "docker-compose.prod.yml", []string{
		"ollama:",
		"ollama_storage:/root/.ollama",
		"OLLAMA_BASE_URL=${OLLAMA_BASE_URL:-http://ollama:11434}",
		"ollama:\n        condition: service_started",
		"ollama_storage:",
	}, []string{
		"test: [\"CMD\", \"ollama\", \"list\"]",
		"ollama-init:",
		`"http://ollama:11434/api/tags"`,
		`"name":"qwen3.5:0.8b"`,
		`"name":"nomic-embed-text"`,
	})
}

func TestReadmeDocumentsBundledOllamaModelPull(t *testing.T) {
	content := readProjectFile(t, "README.md")
	expected := []string{
		"`ollama`",
		"docker compose exec ollama ollama pull <模型名>",
		"docker compose exec ollama ollama list",
		"`qwen3.5:0.8b`",
		"`nomic-embed-text`",
	}

	for _, item := range expected {
		if !strings.Contains(content, item) {
			t.Fatalf("README.md missing expected Ollama guidance %q", item)
		}
	}
	unexpected := []string{
		"`ollama-init`",
		"自动拉取以下默认模型",
	}
	for _, item := range unexpected {
		if strings.Contains(content, item) {
			t.Fatalf("README.md must not include removed automatic Ollama guidance %q", item)
		}
	}
}

func TestComposeSupportsGlobalAndPerServicePortBindHosts(t *testing.T) {
	assertComposeHasPortBindingControls(t, "docker-compose.yml", []string{
		`"${QDRANT_HTTP_BIND_HOST:-${PORT_BIND_HOST:-127.0.0.1}}:${QDRANT_HTTP_PORT:-6333}:6333"`,
		`"${QDRANT_GRPC_BIND_HOST:-${PORT_BIND_HOST:-127.0.0.1}}:${QDRANT_GRPC_PORT:-6334}:6334"`,
		`"${OLLAMA_BIND_HOST:-${PORT_BIND_HOST:-127.0.0.1}}:${OLLAMA_PORT:-11434}:11434"`,
		`"${BACKEND_BIND_HOST:-${PORT_BIND_HOST:-127.0.0.1}}:${BACKEND_PORT:-8080}:8080"`,
		`"${FRONTEND_BIND_HOST:-${PORT_BIND_HOST:-127.0.0.1}}:${FRONTEND_PORT:-4173}:4173"`,
	})
}

func TestAppComposeSupportsGlobalAndPerServicePortBindHosts(t *testing.T) {
	assertComposeHasPortBindingControls(t, "docker-compose.app.yml", []string{
		`"${QDRANT_HTTP_BIND_HOST:-${PORT_BIND_HOST:-127.0.0.1}}:${QDRANT_HTTP_PORT:-6333}:6333"`,
		`"${QDRANT_GRPC_BIND_HOST:-${PORT_BIND_HOST:-127.0.0.1}}:${QDRANT_GRPC_PORT:-6334}:6334"`,
		`"${OLLAMA_BIND_HOST:-${PORT_BIND_HOST:-127.0.0.1}}:${OLLAMA_PORT:-11434}:11434"`,
		`"${BACKEND_BIND_HOST:-${PORT_BIND_HOST:-127.0.0.1}}:${BACKEND_PORT:-8080}:8080"`,
		`"${FRONTEND_BIND_HOST:-${PORT_BIND_HOST:-127.0.0.1}}:${FRONTEND_PORT:-4173}:4173"`,
	})
}

func TestProdComposeSupportsGlobalAndPerServicePortBindHosts(t *testing.T) {
	assertComposeHasPortBindingControls(t, "docker-compose.prod.yml", []string{
		`"${QDRANT_HTTP_BIND_HOST:-${PORT_BIND_HOST:-127.0.0.1}}:${QDRANT_HTTP_PORT:-6333}:6333"`,
		`"${OLLAMA_BIND_HOST:-${PORT_BIND_HOST:-127.0.0.1}}:${OLLAMA_PORT:-11434}:11434"`,
		`"${BACKEND_BIND_HOST:-${PORT_BIND_HOST:-127.0.0.1}}:${BACKEND_PORT:-8080}:8080"`,
		`"${FRONTEND_BIND_HOST:-${PORT_BIND_HOST:-127.0.0.1}}:${FRONTEND_PORT:-4173}:4173"`,
	})
}

func TestEnvExampleDocumentsPortBindHostVariables(t *testing.T) {
	content := readProjectFile(t, ".env.example")
	expected := []string{
		"PORT_BIND_HOST=127.0.0.1",
		"BACKEND_BIND_HOST=",
		"FRONTEND_BIND_HOST=",
		"OLLAMA_BIND_HOST=",
		"QDRANT_HTTP_BIND_HOST=",
		"QDRANT_GRPC_BIND_HOST=",
	}
	for _, item := range expected {
		if !strings.Contains(content, item) {
			t.Fatalf(".env.example missing expected port bind variable %q", item)
		}
	}
}

func TestReadmeDocumentsPortBindHostControls(t *testing.T) {
	content := readProjectFile(t, "README.md")
	expected := []string{
		"`PORT_BIND_HOST`",
		"`BACKEND_BIND_HOST`",
		"`FRONTEND_BIND_HOST`",
		"`OLLAMA_BIND_HOST`",
		"`QDRANT_HTTP_BIND_HOST`",
		"`QDRANT_GRPC_BIND_HOST`",
		"`127.0.0.1`",
		"`0.0.0.0`",
	}
	for _, item := range expected {
		if !strings.Contains(content, item) {
			t.Fatalf("README.md missing expected port binding guidance %q", item)
		}
	}
}

func assertComposeHasPersistentPaths(t *testing.T, name string, expected []string) {
	t.Helper()

	content := readProjectFile(t, name)
	for _, item := range expected {
		if !strings.Contains(content, item) {
			t.Fatalf("%s missing expected persistent path %q", name, item)
		}
	}
}

func assertComposeHasOllamaStack(t *testing.T, name string, expected []string, unexpected []string) {
	t.Helper()

	content := readProjectFile(t, name)
	for _, item := range expected {
		if !strings.Contains(content, item) {
			t.Fatalf("%s missing expected Ollama stack item %q", name, item)
		}
	}
	for _, item := range unexpected {
		if strings.Contains(content, item) {
			t.Fatalf("%s must not include removed Ollama stack item %q", name, item)
		}
	}
}

func assertComposeHasPortBindingControls(t *testing.T, name string, expected []string) {
	t.Helper()

	content := readProjectFile(t, name)
	for _, item := range expected {
		if !strings.Contains(content, item) {
			t.Fatalf("%s missing expected port binding control %q", name, item)
		}
	}
}

func readProjectFile(t *testing.T, parts ...string) string {
	t.Helper()

	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to resolve current test file")
	}

	projectRoot := filepath.Clean(filepath.Join(filepath.Dir(currentFile), "..", "..", ".."))
	targetPath := filepath.Join(append([]string{projectRoot}, parts...)...)
	content, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatalf("read %s: %v", targetPath, err)
	}
	// Windows 检出使用 CRLF；配置内容断言应忽略平台换行差异。
	return strings.ReplaceAll(string(content), "\r\n", "\n")
}
