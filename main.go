package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ==================== 配置 ====================

var (
	apiKey   = os.Getenv("OPENROUTER_API_KEY")
	siteURL  = getEnvOrDefault("SITE_URL", "https://ai-assistant.local")
	siteName = getEnvOrDefault("SITE_NAME", "AI Assistant")
)

var defaultWorkDir = func() string {
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, "work")
	os.MkdirAll(dir, 0755)
	return dir
}()

var models = map[string]string{
	"claude-4.6-sonnet":    "anthropic/claude-sonnet-4.6",
	"claude-4.6-opus":      "anthropic/claude-opus-4.6",
	"openai/gpt-5.2-codex": "openai/gpt-5.2-codex",
	"claude-4-sonnet":      "anthropic/claude-sonnet-4",
	"claude-4-opus":        "anthropic/claude-opus-4",
	"claude-3.5-sonnet":    "anthropic/claude-3.5-sonnet",
	"gpt-4o":               "openai/gpt-4o",
	"gpt-4o-mini":          "openai/gpt-4o-mini",
	"z-ai/glm-4.7":         "z-ai/glm-4.7",
	"deepseek-chat":        "deepseek/deepseek-chat",
	"openrouter/free":      "openrouter/free",
	"deepseek-r1":          "deepseek/deepseek-r1",
	"deepseek-coder-v2":    "deepseek/deepseek-coder",
}

// ==================== 全局状态 ====================

var (
	userProjectPaths = make(map[string]string)
	projectPathsMu   sync.RWMutex

	conversations   = make(map[string][]Message)
	conversationsMu sync.RWMutex

	activeRequests   = make(map[string]*RequestState)
	activeRequestsMu sync.Mutex
)

type RequestState struct {
	Cancelled bool
}

// ==================== 数据结构 ====================

type Message struct {
	Role    string      `json:"role"`
	Content interface{} `json:"content"`
}

type ToolCall struct {
	Name       string                 `json:"name"`
	Parameters map[string]interface{} `json:"parameters"`
}

type ToolResult struct {
	Tool   string `json:"tool"`
	Result string `json:"result"`
}

// ==================== 辅助函数 ====================

func getEnvOrDefault(key, defaultVal string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultVal
}

func getWorkDir(sessionID string) string {
	projectPathsMu.RLock()
	defer projectPathsMu.RUnlock()
	if p, ok := userProjectPaths[sessionID]; ok {
		return p
	}
	return defaultWorkDir
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// ==================== 工具函数 ====================

func getCurrentTime() string {
	now := time.Now()
	weekdays := []string{"星期一", "星期二", "星期三", "星期四", "星期五", "星期六", "星期日"}
	weekday := weekdays[int(now.Weekday()+6)%7]
	return fmt.Sprintf("当前时间: %s %s %s",
		now.Format("2006年01月02日"),
		weekday,
		now.Format("15:04:05"),
	)
}

func webSearch(query string) string {
	params := url.Values{}
	params.Set("q", query)
	params.Set("format", "json")
	params.Set("no_html", "1")
	params.Set("skip_disambig", "1")

	resp, err := http.Get("https://api.duckduckgo.com/?" + params.Encode())
	if err != nil {
		return "搜索失败: " + err.Error()
	}
	defer resp.Body.Close()

	var data map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return "搜索失败: " + err.Error()
	}

	var results []string
	if abstract, ok := data["AbstractText"].(string); ok && abstract != "" {
		results = append(results, "摘要: "+abstract)
	}
	if topics, ok := data["RelatedTopics"].([]interface{}); ok {
		count := 0
		for _, t := range topics {
			if count >= 5 {
				break
			}
			if topic, ok := t.(map[string]interface{}); ok {
				if text, ok := topic["Text"].(string); ok {
					results = append(results, text)
					count++
				}
			}
		}
	}
	if len(results) == 0 {
		return "未找到相关结果"
	}
	return strings.Join(results, "\n")
}

func readFile(filePath, sessionID string) string {
	workDir := getWorkDir(sessionID)
	fullPath := filepath.Join(workDir, filePath)
	if _, err := os.Stat(fullPath); os.IsNotExist(err) {
		return "错误: 文件不存在 " + fullPath
	}
	content, err := os.ReadFile(fullPath)
	if err != nil {
		return "读取文件失败: " + err.Error()
	}
	return fmt.Sprintf("文件内容 (%s):\n```\n%s\n```", filePath, string(content))
}

func writeFile(filePath, content, sessionID string) string {
	workDir := getWorkDir(sessionID)
	fullPath := filepath.Join(workDir, filePath)
	parent := filepath.Dir(fullPath)
	if parent != "" {
		os.MkdirAll(parent, 0755)
	}
	if err := os.WriteFile(fullPath, []byte(content), 0644); err != nil {
		return "写入文件失败: " + err.Error()
	}
	return "成功写入文件: " + fullPath
}

func listFiles(directory, sessionID string) string {
	if directory == "" {
		directory = "."
	}
	workDir := getWorkDir(sessionID)
	fullPath := filepath.Join(workDir, directory)
	if _, err := os.Stat(fullPath); os.IsNotExist(err) {
		return "错误: 目录不存在 " + fullPath
	}
	entries, err := os.ReadDir(fullPath)
	if err != nil {
		return "列出文件失败: " + err.Error()
	}
	var items []string
	for _, entry := range entries {
		if entry.IsDir() {
			items = append(items, "📁 "+entry.Name()+"/")
		} else {
			info, _ := entry.Info()
			size := int64(0)
			if info != nil {
				size = info.Size()
			}
			items = append(items, fmt.Sprintf("📄 %s (%d bytes)", entry.Name(), size))
		}
	}
	return fmt.Sprintf("目录 %s (项目路径: %s):\n%s", directory, workDir, strings.Join(items, "\n"))
}

func executeCommand(command, cwd, sessionID string) string {
	dangerousCommands := []string{"rm -rf /", "dd if=", "mkfs", ":(){:|:&};:"}
	for _, dc := range dangerousCommands {
		if strings.Contains(command, dc) {
			return "错误: 检测到危险命令，已拒绝执行"
		}
	}

	workDir := getWorkDir(sessionID)
	workPath := workDir
	if cwd != "" {
		workPath = filepath.Join(workDir, cwd)
	}

	cmd := exec.Command("sh", "-c", command)
	cmd.Dir = workPath

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	done := make(chan error, 1)
	go func() { done <- cmd.Run() }()

	var returnCode int
	select {
	case err := <-done:
		if err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok {
				returnCode = exitErr.ExitCode()
			} else {
				returnCode = -1
			}
		}
	case <-time.After(30 * time.Second):
		cmd.Process.Kill()
		return "错误: 命令执行超时（30秒）"
	}

	output := fmt.Sprintf("命令: %s\n工作目录: %s\n返回码: %d\n", command, workPath, returnCode)
	if stdout.Len() > 0 {
		output += "标准输出:\n" + stdout.String() + "\n"
	}
	if stderr.Len() > 0 {
		output += "错误输出:\n" + stderr.String() + "\n"
	}
	return output
}

// ==================== 工具调用解析与执行 ====================

var toolPattern = regexp.MustCompile(`(?s)<tool>(.*?)</tool>`)

func parseToolCalls(message string) []ToolCall {
	var toolCalls []ToolCall
	matches := toolPattern.FindAllStringSubmatch(message, -1)
	for _, match := range matches {
		var tc ToolCall
		if err := json.Unmarshal([]byte(strings.TrimSpace(match[1])), &tc); err == nil {
			toolCalls = append(toolCalls, tc)
		}
	}
	return toolCalls
}

func getString(params map[string]interface{}, key, defaultVal string) string {
	if v, ok := params[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return defaultVal
}

func executeTools(toolCalls []ToolCall, sessionID string) []ToolResult {
	var results []ToolResult
	for _, tc := range toolCalls {
		var result string
		switch tc.Name {
		case "get_current_time":
			result = getCurrentTime()
		case "web_search":
			query := getString(tc.Parameters, "query", "")
			result = webSearch(query)
		case "read_file":
			fp := getString(tc.Parameters, "filepath", "")
			result = readFile(fp, sessionID)
		case "write_file":
			fp := getString(tc.Parameters, "filepath", "")
			content := getString(tc.Parameters, "content", "")
			result = writeFile(fp, content, sessionID)
		case "list_files":
			dir := getString(tc.Parameters, "directory", ".")
			result = listFiles(dir, sessionID)
		case "execute_command":
			command := getString(tc.Parameters, "command", "")
			cwd := getString(tc.Parameters, "cwd", "")
			result = executeCommand(command, cwd, sessionID)
		default:
			result = "未知工具: " + tc.Name
		}
		results = append(results, ToolResult{Tool: tc.Name, Result: result})
	}
	return results
}

// ==================== API 消息构建 ====================

func buildAPIMessages(history []Message) []map[string]interface{} {
	var apiMessages []map[string]interface{}
	for _, msg := range history {
		role := msg.Role
		content := msg.Content
		switch role {
		case "system", "assistant":
			apiMessages = append(apiMessages, map[string]interface{}{
				"role":    role,
				"content": content,
			})
		case "user":
			switch c := content.(type) {
			case string:
				apiMessages = append(apiMessages, map[string]interface{}{
					"role":    "user",
					"content": c,
				})
			case []interface{}:
				hasImage := false
				for _, item := range c {
					if m, ok := item.(map[string]interface{}); ok {
						if m["type"] == "image_url" {
							hasImage = true
							break
						}
					}
				}
				if hasImage {
					apiMessages = append(apiMessages, map[string]interface{}{
						"role":    "user",
						"content": c,
					})
				} else {
					var texts []string
					for _, item := range c {
						if m, ok := item.(map[string]interface{}); ok {
							if m["type"] == "text" {
								if t, ok := m["text"].(string); ok {
									texts = append(texts, t)
								}
							}
						}
					}
					apiMessages = append(apiMessages, map[string]interface{}{
						"role":    "user",
						"content": strings.Join(texts, "\n"),
					})
				}
			default:
				apiMessages = append(apiMessages, map[string]interface{}{
					"role":    "user",
					"content": fmt.Sprintf("%v", content),
				})
			}
		}
	}
	return apiMessages
}

// ==================== HTTP 处理器 ====================

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func indexHandler(w http.ResponseWriter, r *http.Request) {
	tmplBytes, err := os.ReadFile("templates/index.html")
	if err != nil {
		http.Error(w, "模板文件不存在: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// 替换 Jinja2 变量
	html := string(tmplBytes)
	html = strings.ReplaceAll(html, "{{ default_work_dir }}", defaultWorkDir)

	// 替换模型列表循环
	var modelOptions strings.Builder
	for key := range models {
		modelOptions.WriteString(`<option value="` + key + `">` + key + `</option>
`)
	}
	loopStart := "{% for key, value in models.items() %}"
	loopEnd := "{% endfor %}"
	optionTemplate := `<option value="{{ key }}">{{ key }}</option>`
	// 找到循环块并替换
	startIdx := strings.Index(html, loopStart)
	endIdx := strings.Index(html, loopEnd)
	if startIdx != -1 && endIdx != -1 {
		html = html[:startIdx] + modelOptions.String() + html[endIdx+len(loopEnd):]
	} else {
		// 单独替换
		html = strings.ReplaceAll(html, loopStart, "")
		html = strings.ReplaceAll(html, optionTemplate, modelOptions.String())
		html = strings.ReplaceAll(html, loopEnd, "")
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(html))
}

func getModelsHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, models)
}

func setProjectPathHandler(w http.ResponseWriter, r *http.Request) {
	var data map[string]string
	if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
		writeJSON(w, map[string]interface{}{"success": false, "error": "无效请求"})
		return
	}
	sessionID := data["session_id"]
	if sessionID == "" {
		sessionID = "default"
	}
	projectPath := data["project_path"]
	if projectPath == "" {
		writeJSON(w, map[string]interface{}{"success": false, "error": "项目路径不能为空"})
		return
	}
	if strings.HasPrefix(projectPath, "~/") {
		home, _ := os.UserHomeDir()
		projectPath = filepath.Join(home, projectPath[2:])
	}
	info, err := os.Stat(projectPath)
	if os.IsNotExist(err) {
		writeJSON(w, map[string]interface{}{"success": false, "error": "路径不存在: " + projectPath})
		return
	}
	if !info.IsDir() {
		writeJSON(w, map[string]interface{}{"success": false, "error": "不是有效的目录: " + projectPath})
		return
	}
	projectPathsMu.Lock()
	userProjectPaths[sessionID] = projectPath
	projectPathsMu.Unlock()
	writeJSON(w, map[string]interface{}{"success": true, "project_path": projectPath})
}

func getProjectPathHandler(w http.ResponseWriter, r *http.Request) {
	var data map[string]string
	json.NewDecoder(r.Body).Decode(&data)
	sessionID := data["session_id"]
	if sessionID == "" {
		sessionID = "default"
	}
	writeJSON(w, map[string]interface{}{"project_path": getWorkDir(sessionID)})
}

func chatStreamHandler(w http.ResponseWriter, r *http.Request) {
	var data map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
		http.Error(w, "无效请求", http.StatusBadRequest)
		return
	}

	message, _ := data["message"].(string)
	modelKey, _ := data["model"].(string)
	if modelKey == "" {
		modelKey = "claude-4-sonnet"
	}
	sessionID, _ := data["session_id"].(string)
	if sessionID == "" {
		sessionID = "default"
	}
	imagesRaw, _ := data["images"].([]interface{})

	model, ok := models[modelKey]
	if !ok {
		model = models["claude-4-sonnet"]
	}
	fmt.Printf("[MODEL] session=%s model_key=%s model=%s\n", sessionID, modelKey, model)

	conversationsMu.Lock()
	if _, exists := conversations[sessionID]; !exists {
		conversations[sessionID] = nil
	}
	history := conversations[sessionID]

	if len(history) == 0 {
		workDir := getWorkDir(sessionID)
		currentTime := getCurrentTime()
		systemPrompt := fmt.Sprintf(`你是一个功能强大的 AI 助手，可以帮助用户完成各种任务。

%s

当前项目路径: %s

你可以使用以下工具：
1. get_current_time() - 获取当前日期和时间
2. web_search(query) - 搜索网络信息
3. read_file(filepath) - 读取文件内容
4. write_file(filepath, content) - 写入文件
5. list_files(directory) - 列出目录文件
6. execute_command(command, cwd) - 执行命令

当需要使用工具时，请以以下格式返回：
<tool>{"name": "tool_name", "parameters": {"param1": "value1"}}</tool>

重要：当用户问时间、日期、星期几时，必须调用 get_current_time() 工具获取准确的当前时间！`, currentTime, workDir)
		history = append(history, Message{Role: "system", Content: systemPrompt})
	}

	var validImages []string
	for _, img := range imagesRaw {
		if s, ok := img.(string); ok && strings.HasPrefix(s, "data:image") {
			validImages = append(validImages, s)
		}
	}

	if len(validImages) > 0 {
		var userContent []interface{}
		if message != "" {
			userContent = append(userContent, map[string]interface{}{"type": "text", "text": message})
		}
		for _, imgData := range validImages {
			userContent = append(userContent, map[string]interface{}{
				"type":      "image_url",
				"image_url": map[string]interface{}{"url": imgData},
			})
		}
		history = append(history, Message{Role: "user", Content: userContent})
	} else {
		history = append(history, Message{Role: "user", Content: message})
	}

	conversations[sessionID] = history
	conversationsMu.Unlock()

	requestID := sessionID + "_" + strconv.Itoa(len(history))
	activeRequestsMu.Lock()
	activeRequests[requestID] = &RequestState{}
	activeRequestsMu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher, _ := w.(http.Flusher)

	sendSSE := func(v map[string]interface{}) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", string(b))
		if flusher != nil {
			flusher.Flush()
		}
	}

	isCancelled := func() bool {
		activeRequestsMu.Lock()
		defer activeRequestsMu.Unlock()
		if rs, ok := activeRequests[requestID]; ok {
			return rs.Cancelled
		}
		return false
	}

	defer func() {
		activeRequestsMu.Lock()
		delete(activeRequests, requestID)
		activeRequestsMu.Unlock()
	}()

	reqHeaders := map[string]string{
		"Authorization": "Bearer " + apiKey,
		"Content-Type":  "application/json",
		"HTTP-Referer":  siteURL,
		"X-Title":       siteName,
	}

	maxIterations := 5
	for iteration := 1; iteration <= maxIterations; iteration++ {
		if isCancelled() {
			sendSSE(map[string]interface{}{"content": "\n\n⏹️ 已停止生成"})
			sendSSE(map[string]interface{}{"done": true})
			return
		}

		conversationsMu.RLock()
		currentHistory := conversations[sessionID]
		conversationsMu.RUnlock()

		apiMessages := buildAPIMessages(currentHistory)

		payload := map[string]interface{}{
			"model":       model,
			"messages":    apiMessages,
			"max_tokens":  4096,
			"temperature": 0.7,
			"stream":      true,
		}

		fmt.Printf("[API] iteration=%d model=%s msgs=%d\n", iteration, model, len(apiMessages))

		payloadBytes, _ := json.Marshal(payload)
		req, _ := http.NewRequest("POST", "https://openrouter.ai/api/v1/chat/completions", bytes.NewReader(payloadBytes))
		for k, v := range reqHeaders {
			req.Header.Set(k, v)
		}

		client := &http.Client{Timeout: 120 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			if strings.Contains(err.Error(), "timeout") {
				sendSSE(map[string]interface{}{"content": "❌ 请求超时，请重试"})
			} else {
				sendSSE(map[string]interface{}{"content": "❌ 连接错误: " + err.Error()})
			}
			sendSSE(map[string]interface{}{"done": true})
			return
		}

		if resp.StatusCode != 200 {
			bodyBytes, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			errorBody := string(bodyBytes)
			errorMsg := errorBody
			var errorJSON map[string]interface{}
			if json.Unmarshal(bodyBytes, &errorJSON) == nil {
				if errObj, ok := errorJSON["error"].(map[string]interface{}); ok {
					if msg, ok := errObj["message"].(string); ok {
						errorMsg = msg
					}
				}
			}
			fmt.Printf("[API ERROR] status=%d body=%s\n", resp.StatusCode, errorBody)
			if resp.StatusCode == 403 && strings.Contains(strings.ToLower(errorMsg), "region") {
				sendSSE(map[string]interface{}{"content": fmt.Sprintf("⚠️ 模型 %s 在当前区域不可用，请尝试其他模型（如 deepseek-chat）", model)})
			} else {
				sendSSE(map[string]interface{}{"content": fmt.Sprintf("❌ API 错误 (%d): %s", resp.StatusCode, errorMsg)})
			}
			sendSSE(map[string]interface{}{"done": true})
			return
		}

		fullResponse := ""
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			if isCancelled() {
				resp.Body.Close()
				sendSSE(map[string]interface{}{"content": "\n\n⏹️ 已停止生成"})
				sendSSE(map[string]interface{}{"done": true})
				return
			}
			line := scanner.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			dataStr := line[6:]
			if strings.TrimSpace(dataStr) == "[DONE]" {
				break
			}
			var chunk map[string]interface{}
			if err := json.Unmarshal([]byte(dataStr), &chunk); err != nil {
				continue
			}
			if errObj, ok := chunk["error"]; ok {
				errMsg := fmt.Sprintf("%v", errObj)
				if errMap, ok := errObj.(map[string]interface{}); ok {
					if msg, ok := errMap["message"].(string); ok {
						errMsg = msg
					}
				}
				sendSSE(map[string]interface{}{"content": "\n\n❌ " + errMsg})
				sendSSE(map[string]interface{}{"done": true})
				resp.Body.Close()
				return
			}
			if choices, ok := chunk["choices"].([]interface{}); ok && len(choices) > 0 {
				if choice, ok := choices[0].(map[string]interface{}); ok {
					if delta, ok := choice["delta"].(map[string]interface{}); ok {
						if content, ok := delta["content"].(string); ok && content != "" {
							fullResponse += content
							sendSSE(map[string]interface{}{"content": content})
						}
					}
				}
			}
		}
		resp.Body.Close()

		toolCalls := parseToolCalls(fullResponse)
		if len(toolCalls) > 0 {
			toolResults := executeTools(toolCalls, sessionID)
			for _, result := range toolResults {
				resultMsg := fmt.Sprintf("\n\n🔧 工具执行: %s\n%s\n", result.Tool, result.Result)
				sendSSE(map[string]interface{}{"content": resultMsg})
			}
			conversationsMu.Lock()
			conversations[sessionID] = append(conversations[sessionID], Message{Role: "assistant", Content: fullResponse})
			var toolResultTexts []string
			for _, res := range toolResults {
				toolResultTexts = append(toolResultTexts, res.Result)
			}
			conversations[sessionID] = append(conversations[sessionID], Message{
				Role:    "user",
				Content: "工具执行结果:\n" + strings.Join(toolResultTexts, "\n") + "\n\n请基于这些结果继续回复用户。",
			})
			conversationsMu.Unlock()
			continue
		}

		conversationsMu.Lock()
		conversations[sessionID] = append(conversations[sessionID], Message{Role: "assistant", Content: fullResponse})
		conversationsMu.Unlock()
		sendSSE(map[string]interface{}{"done": true})
		return
	}
}

func cancelChatHandler(w http.ResponseWriter, r *http.Request) {
	var data map[string]string
	json.NewDecoder(r.Body).Decode(&data)
	sessionID := data["session_id"]
	if sessionID == "" {
		sessionID = "default"
	}
	activeRequestsMu.Lock()
	for requestID, rs := range activeRequests {
		if strings.HasPrefix(requestID, sessionID) {
			rs.Cancelled = true
		}
	}
	activeRequestsMu.Unlock()
	writeJSON(w, map[string]interface{}{"success": true})
}

func clearHistoryHandler(w http.ResponseWriter, r *http.Request) {
	var data map[string]string
	json.NewDecoder(r.Body).Decode(&data)
	sessionID := data["session_id"]
	if sessionID == "" {
		sessionID = "default"
	}
	conversationsMu.Lock()
	conversations[sessionID] = nil
	conversationsMu.Unlock()
	writeJSON(w, map[string]interface{}{"success": true})
}

func debugTestHandler(w http.ResponseWriter, r *http.Request) {
	var data map[string]string
	json.NewDecoder(r.Body).Decode(&data)
	modelKey := data["model"]
	if modelKey == "" {
		modelKey = "claude-4-sonnet"
	}
	model, ok := models[modelKey]
	if !ok {
		model = models["claude-4-sonnet"]
	}

	payload := map[string]interface{}{
		"model": model,
		"messages": []map[string]interface{}{
			{"role": "user", "content": "Hi, just testing. Reply with 'OK'."},
		},
		"max_tokens": 10,
		"stream":     false,
	}
	payloadBytes, _ := json.Marshal(payload)
	req, _ := http.NewRequest("POST", "https://openrouter.ai/api/v1/chat/completions", bytes.NewReader(payloadBytes))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("HTTP-Referer", siteURL)
	req.Header.Set("X-Title", siteName)

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	defer resp.Body.Close()
	bodyBytes, _ := io.ReadAll(resp.Body)

	result := map[string]interface{}{
		"status": resp.StatusCode,
		"headers_sent": map[string]interface{}{
			"HTTP-Referer":  siteURL,
			"X-Title":       siteName,
			"Authorization": "Bearer " + apiKey[:minInt(10, len(apiKey))] + "...",
		},
	}
	if resp.StatusCode == 200 {
		var respData interface{}
		json.Unmarshal(bodyBytes, &respData)
		result["response"] = respData
	} else {
		result["response"] = string(bodyBytes)
	}
	writeJSON(w, result)
}

// ==================== 主函数 ====================

func main() {
	if apiKey == "" {
		fmt.Println("❌ 错误：未设置 OPENROUTER_API_KEY 环境变量")
		os.Exit(1)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", indexHandler)
	mux.HandleFunc("/api/models", getModelsHandler)
	mux.HandleFunc("/api/project/set", setProjectPathHandler)
	mux.HandleFunc("/api/project/get", getProjectPathHandler)
	mux.HandleFunc("/api/chat/stream", chatStreamHandler)
	mux.HandleFunc("/api/chat/cancel", cancelChatHandler)
	mux.HandleFunc("/api/clear", clearHistoryHandler)
	mux.HandleFunc("/api/debug/test", debugTestHandler)

	fmt.Println("🚀 启动 AI 助手...")
	fmt.Printf("🔑 API Key: %s...\n", apiKey[:minInt(20, len(apiKey))])
	fmt.Printf("📁 默认工作目录: %s\n", defaultWorkDir)
	fmt.Printf("🌐 Site URL: %s\n", siteURL)
	fmt.Printf("📛 Site Name: %s\n", siteName)
	fmt.Println("📍 访问 http://localhost:5000")
	fmt.Println("\n💡 如果遇到区域限制错误，请尝试：")
	fmt.Println("   export SITE_URL='https://your-domain.com'")
	fmt.Println("   export SITE_NAME='Your App Name'")

	if err := http.ListenAndServe("0.0.0.0:5000", mux); err != nil {
		fmt.Println("启动失败:", err)
		os.Exit(1)
	}
}
