package model

// MCPToolCallParams 描述 tools/call 的基础调用参数。
type MCPToolCallParams struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

// MCPAPIToolCallRequest 描述 /api/mcp/tools/:name/call 的普通 HTTP 调用请求体。
type MCPAPIToolCallRequest struct {
	Arguments map[string]any `json:"arguments"`
}

// JSONRPCRequest 表示 MCP HTTP 入口接收的 JSON-RPC 请求基础结构。
type JSONRPCRequest struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      any            `json:"id"`
	Method  string         `json:"method"`
	Params  map[string]any `json:"params"`
}

// JSONRPCResponse 表示 MCP HTTP 入口返回的 JSON-RPC 响应基础结构。
type JSONRPCResponse struct {
	JSONRPC string        `json:"jsonrpc"`
	ID      any           `json:"id"`
	Result  any           `json:"result,omitempty"`
	Error   *JSONRPCError `json:"error,omitempty"`
}

// JSONRPCError 表示 JSON-RPC 协议中的标准错误对象。
type JSONRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// MCPStandardTool 遵循 MCP 协议 tools/list 标准结构，供 /mcp 端点输出。
type MCPStandardTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// MCPTool 描述 /api/mcp tools/list 返回的扩展工具元信息。
type MCPTool struct {
	Name        string             `json:"name"`
	Description string             `json:"description"`
	InputSchema map[string]any     `json:"inputSchema"`
	Invocation  MCPToolInvocation  `json:"invocation"`
	Parameters  []MCPToolParameter `json:"parameters"`
	Response    []MCPToolResponse  `json:"response"`
}

// MCPToolInvocation 描述工具在 JSON-RPC MCP 和普通 HTTP API 下的调用方式。
type MCPToolInvocation struct {
	JSONRPC MCPToolJSONRPCInvocation `json:"jsonrpc"`
	HTTP    MCPToolHTTPInvocation    `json:"http"`
}

// MCPToolJSONRPCInvocation 描述通过 /mcp 或 /api/mcp 调用 tools/call 的固定格式。
type MCPToolJSONRPCInvocation struct {
	Method string         `json:"method"`
	Params map[string]any `json:"params"`
}

// MCPToolHTTPInvocation 描述通过 /api/mcp/tools/:name/call 调用工具的固定格式。
type MCPToolHTTPInvocation struct {
	Method string         `json:"method"`
	Path   string         `json:"path"`
	Body   map[string]any `json:"body"`
}

// MCPToolParameter 描述单个工具参数，明确是否必填，便于客户端自动生成表单。
type MCPToolParameter struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Required    bool   `json:"required"`
	Description string `json:"description"`
}

// MCPToolResponse 描述工具 structuredContent 中的关键响应字段。
type MCPToolResponse struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Description string `json:"description"`
}

// MCPChatAskArguments 描述 chat_ask 工具的输入参数。
type MCPChatAskArguments struct {
	Message         string `json:"message"`
	KnowledgeBaseID string `json:"knowledgeBaseId,omitempty"`
	DocumentID      string `json:"documentId,omitempty"`
	ConversationID  string `json:"conversationId,omitempty"`
	Scope           string `json:"scope,omitempty"`
}

// MCPKnowledgeBaseSearchArguments 描述 knowledge_base_search 工具的输入参数。
type MCPKnowledgeBaseSearchArguments struct {
	Query           string `json:"query"`
	KnowledgeBaseID string `json:"knowledgeBaseId,omitempty"`
	DocumentID      string `json:"documentId,omitempty"`
	TopK            int    `json:"topK,omitempty"`
	Scope           string `json:"scope,omitempty"`
}

// MCPKnowledgeBaseCreateArguments 描述 knowledge_base.create 工具的输入参数。
type MCPKnowledgeBaseCreateArguments struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// MCPDocumentUploadArguments 描述 document_upload 工具的输入参数。
type MCPDocumentUploadArguments struct {
	KnowledgeBaseID string `json:"knowledgeBaseId"`
	Filename        string `json:"filename,omitempty"`
	Content         string `json:"content"`
	Async           bool   `json:"async,omitempty"`
}

// MCPDocumentAppendArguments 描述 document_append 工具的输入参数。
type MCPDocumentAppendArguments struct {
	KnowledgeBaseID string `json:"knowledgeBaseId"`
	DocumentID      string `json:"documentId"`
	Content         string `json:"content"`
	Async           bool   `json:"async,omitempty"`
}

// MCPDocumentUpdateArguments 描述 document_update 工具的输入参数。
type MCPDocumentUpdateArguments struct {
	KnowledgeBaseID string `json:"knowledgeBaseId"`
	DocumentID      string `json:"documentId"`
	Content         string `json:"content"`
	Async           bool   `json:"async,omitempty"`
}

// MCPDocumentDeleteArguments 描述 document.delete 工具的输入参数。
type MCPDocumentDeleteArguments struct {
	KnowledgeBaseID string `json:"knowledgeBaseId"`
	DocumentID      string `json:"documentId"`
}

// MCPKnowledgeBaseReadArguments 描述按知识库读取只读信息的工具参数。
type MCPKnowledgeBaseReadArguments struct {
	KnowledgeBaseID string `json:"knowledgeBaseId"`
}

// MCPDocumentReadArguments 描述文档详情和摘要工具的输入参数。
type MCPDocumentReadArguments struct {
	KnowledgeBaseID string `json:"knowledgeBaseId"`
	DocumentID      string `json:"documentId"`
	FocusChunkID    string `json:"focusChunkId,omitempty"`
}

// MCPStructuredDataQueryArguments 描述结构化数据确定性查询工具的输入参数。
type MCPStructuredDataQueryArguments struct {
	Query           string `json:"query"`
	KnowledgeBaseID string `json:"knowledgeBaseId,omitempty"`
	DocumentID      string `json:"documentId,omitempty"`
}

// MCPConversationGetArguments 描述按会话 ID 读取完整会话的输入参数。
type MCPConversationGetArguments struct {
	ConversationID string `json:"conversationId"`
}

// MCPJobGetArguments 描述 job_get 工具的输入参数。
type MCPJobGetArguments struct {
	JobID string `json:"jobId"`
}

// MCPExplicitRuleListArguments 描述 explicit_rule_list 工具的输入参数。
type MCPExplicitRuleListArguments struct {
	KnowledgeBaseID string `json:"knowledgeBaseId"`
	Status          string `json:"status,omitempty"`
	Module          string `json:"module,omitempty"`
	Query           string `json:"query,omitempty"`
}

// MCPExplicitRuleUpsertArguments 描述 explicit_rule_upsert 工具的输入参数。
type MCPExplicitRuleUpsertArguments struct {
	KnowledgeBaseID string   `json:"knowledgeBaseId"`
	ID              string   `json:"id,omitempty"`
	Module          string   `json:"module,omitempty"`
	Title           string   `json:"title"`
	Rule            string   `json:"rule"`
	Priority        int      `json:"priority,omitempty"`
	EffectiveDate   string   `json:"effectiveDate,omitempty"`
	SourceDocIDs    []string `json:"sourceDocIds,omitempty"`
	ConfirmedBy     string   `json:"confirmedBy,omitempty"`
	SupersedesID    string   `json:"supersedesId,omitempty"`
}

// MCPExplicitRuleArchiveArguments 描述 explicit_rule_archive 工具的输入参数。
type MCPExplicitRuleArchiveArguments struct {
	KnowledgeBaseID string `json:"knowledgeBaseId"`
	RuleID          string `json:"ruleId"`
	Reason          string `json:"reason"`
}

// MCPResourceReadParams 描述 resources/read 的输入参数。
type MCPResourceReadParams struct {
	URI string `json:"uri"`
}
