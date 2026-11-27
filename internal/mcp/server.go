package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/oscillatelabsllc/engram/internal/backup"
	"github.com/oscillatelabsllc/engram/internal/db"
	"github.com/oscillatelabsllc/engram/internal/health"
	"github.com/oscillatelabsllc/engram/internal/models"
)

// Embedder generates vector embeddings for text
type Embedder interface {
	Generate(ctx context.Context, text string) ([]float32, error)
	// Model returns the embedding model name, used to stamp provenance
	Model() string
}

// EmbeddingHealth reports the latest embedding-endpoint probe result
type EmbeddingHealth interface {
	Status() health.EmbeddingStatus
}

// SnapshotStatus reports the most recent database snapshot
type SnapshotStatus interface {
	Status() backup.Status
}

// SetSnapshots attaches the snapshot scheduler whose latest outcome the
// get_status tool reports. Optional.
func (s *Server) SetSnapshots(sn SnapshotStatus) {
	s.snapshots = sn
}

// Server implements the MCP server for Engram
type Server struct {
	store           *db.Store
	embedder        Embedder
	embeddingHealth EmbeddingHealth
	snapshots       SnapshotStatus
	mcpServer       *server.MCPServer
}

// SetEmbeddingHealth attaches a background embedding prober whose snapshot is
// reported by the get_status tool. Optional.
func (s *Server) SetEmbeddingHealth(h EmbeddingHealth) {
	s.embeddingHealth = h
}

// NewServer creates a new MCP server
func NewServer(store *db.Store, embedder Embedder) *Server {
	s := &Server{
		store:    store,
		embedder: embedder,
	}

	// Create MCP server with tools
	s.mcpServer = server.NewMCPServer(
		"Engram Memory System",
		"1.0.0",
		server.WithToolCapabilities(true),
	)

	// Register tools
	s.registerTools()

	return s
}

// registerTools registers all MCP tools
func (s *Server) registerTools() {
	// add_memory tool
	s.mcpServer.AddTool(mcp.Tool{
		Name:        "add_memory",
		Description: "Store a new episode in memory. Keep each episode to one topic: if the content covers several unrelated subjects, store one episode per subject. Multi-topic episodes dilute the embedding and rank poorly for every topic they contain. Make one add_memory call per episode, with each field passed as its own parameter.",
		InputSchema: mcp.ToolInputSchema{
			Type: "object",
			Properties: map[string]interface{}{
				"content": map[string]interface{}{
					"type":        "string",
					"description": "The episode content to store",
				},
				"name": map[string]interface{}{
					"type":        "string",
					"description": "Human-readable label for the episode",
				},
				"source": map[string]interface{}{
					"type":        "string",
					"description": "Identifier for what created this memory (e.g., 'claude-desktop', 'claude-code', 'my-app'). Use a consistent value per client so you can filter by it later.",
				},
				"source_model": map[string]interface{}{
					"type":        "string",
					"description": "Model that created this episode (e.g., 'opus-4.6')",
				},
				"source_description": map[string]interface{}{
					"type":        "string",
					"description": "Freeform context about the episode",
				},
				"group_id": map[string]interface{}{
					"type":        "string",
					"description": "Advanced: namespace for multi-tenant isolation. Omit this in almost all cases — the server assigns a default automatically. Only set if you are deliberately partitioning memories between separate users or contexts.",
				},
				"tags": map[string]interface{}{
					"type": "array",
					"items": map[string]interface{}{
						"type": "string",
					},
					"description": "Tags for categorization, as plain strings (e.g. [\"project\", \"oscillate-labs\"]). Tags are stored in lowercase kebab-case; surrounding quotes, spaces and underscores are normalized. Reuse existing tags rather than inventing near-synonyms (prefer 'preference' over a new 'preferences').",
				},
				"valid_at": map[string]interface{}{
					"type":        "string",
					"description": "When the information became true (ISO 8601)",
				},
				"metadata": map[string]interface{}{
					"type":        "string",
					"description": "JSON string with additional metadata",
				},
			},
			Required: []string{"content", "source"},
		},
	}, s.handleAddMemory)

	// search tool
	s.mcpServer.AddTool(mcp.Tool{
		Name:        "search",
		Description: "Search episodes using semantic similarity, keyword matching, or hybrid mode. For most searches, only provide 'query'. All other parameters are optional secondary filters — omit them unless you have a specific reason to narrow results.\n\nSearch mode guidance:\n- hybrid (recommended): best for most queries — balances semantic understanding with exact term matching.\n- vector: best for concept/intent queries where your words won't match the stored text (e.g. \"deployment preferences\" finding CI/CD memories).\n- keyword: best for exact terms, proper nouns, error codes, or version strings where semantic drift would hurt (e.g. \"mlx_lm.server\").\n\nNote: the default search_mode will change from 'vector' to 'hybrid' in the next major version.",
		InputSchema: mcp.ToolInputSchema{
			Type: "object",
			Properties: map[string]interface{}{
				"query": map[string]interface{}{
					"type":        "string",
					"description": "Natural language text to search for. The system handles semantic matching automatically — just describe what you're looking for.",
				},
				"max_results": map[string]interface{}{
					"type":        "integer",
					"description": "Maximum number of results to return (default: 10)",
				},
				"before": map[string]interface{}{
					"type":        "string",
					"description": "Only return episodes created before this time (ISO 8601). Optional.",
				},
				"after": map[string]interface{}{
					"type":        "string",
					"description": "Only return episodes created after this time (ISO 8601). Optional.",
				},
				"tags": map[string]interface{}{
					"type": "array",
					"items": map[string]interface{}{
						"type": "string",
					},
					"description": "Narrow results to episodes that have ALL of these tags. Only use if you know specific tags were stored. Optional.",
				},
				"source": map[string]interface{}{
					"type":        "string",
					"description": "Advanced filter: narrow results to a specific source client (e.g., 'claude-desktop'). Omit this in almost all cases — it will exclude memories from other sources. Only use if you need results from one specific client.",
				},
				"group_id": map[string]interface{}{
					"type":        "string",
					"description": "Advanced filter: narrow results to a specific group namespace. Omit this in almost all cases — it will exclude memories stored under other group IDs. Only use if you deliberately stored memories under a specific group.",
				},
				"include_expired": map[string]interface{}{
					"type":        "boolean",
					"description": "Include episodes that have been marked as expired (default: false). Optional.",
				},
				"min_similarity": map[string]interface{}{
					"type":        "number",
					"description": "Minimum cosine similarity threshold (0.0-1.0). 0.5 is a reasonable floor to filter noise. Only applies in vector/hybrid mode. Optional.",
				},
				"search_mode": map[string]interface{}{
					"type":        "string",
					"enum":        []string{"vector", "keyword", "hybrid"},
					"description": "How to search: 'vector' (default) finds by meaning, 'keyword' finds by exact words (BM25), 'hybrid' combines both. Use keyword for proper nouns/error codes, vector for concept queries, hybrid for everything else.",
				},
				"search_alpha": map[string]interface{}{
					"type":        "number",
					"description": "Hybrid mode weighting. Higher values (0.7+) favor semantic similarity, lower values (0.3-0.5) favor keyword matching (default: 0.7). For pure keyword search, use search_mode='keyword' instead.",
					"minimum":     0.0,
					"maximum":     1.0,
				},
				"tag_boost": map[string]interface{}{
					"type":        "number",
					"description": "When > 0, tags boost rather than filter: results with matching tags rank higher but untagged results are still returned. 0.0 (default) = tags are hard AND filters that exclude non-matching episodes.",
					"minimum":     0.0,
					"maximum":     2.0,
				},
			},
			Required: []string{},
		},
	}, s.handleSearch)

	// get_episodes tool
	s.mcpServer.AddTool(mcp.Tool{
		Name:        "get_episodes",
		Description: "Retrieve recent episodes in chronological order. All parameters are optional — call with no arguments to get the most recent episodes.",
		InputSchema: mcp.ToolInputSchema{
			Type: "object",
			Properties: map[string]interface{}{
				"max_results": map[string]interface{}{
					"type":        "integer",
					"description": "Maximum number of episodes to return (default: 10)",
				},
				"before": map[string]interface{}{
					"type":        "string",
					"description": "Only return episodes created before this time (ISO 8601). Optional.",
				},
				"after": map[string]interface{}{
					"type":        "string",
					"description": "Only return episodes created after this time (ISO 8601). Optional.",
				},
				"group_id": map[string]interface{}{
					"type":        "string",
					"description": "Advanced filter: narrow results to a specific group namespace. Omit this in almost all cases — it will exclude memories stored under other group IDs. Only use if you deliberately stored memories under a specific group.",
				},
			},
			Required: []string{},
		},
	}, s.handleGetEpisodes)

	// update_episode tool
	s.mcpServer.AddTool(mcp.Tool{
		Name:        "update_episode",
		Description: "Update metadata, tags, or expiration of an episode. Setting expired_at to a past timestamp performs a soft-delete — the episode is hidden from default search but remains recoverable by setting expired_at back to null. Use tags to demote (e.g. add 'deprecated') so callers can filter stale content at query time.",
		InputSchema: mcp.ToolInputSchema{
			Type: "object",
			Properties: map[string]interface{}{
				"id": map[string]interface{}{
					"type":        "string",
					"description": "Episode ID to update",
				},
				"tags": map[string]interface{}{
					"type": "array",
					"items": map[string]interface{}{
						"type": "string",
					},
					"description": "New tags array (replaces existing tags). Add tags like 'deprecated' to demote episodes that should be filtered out at query time.",
				},
				"expired_at": map[string]interface{}{
					"type":        "string",
					"description": "Expiration time (ISO 8601). Set to a past timestamp to soft-delete (hidden from default search, recoverable). Set to a future timestamp to schedule expiration. Pass null to un-expire.",
				},
				"metadata": map[string]interface{}{
					"type":        "string",
					"description": "JSON string with metadata",
				},
			},
			Required: []string{"id"},
		},
	}, s.handleUpdateEpisode)

	// get_status tool
	s.mcpServer.AddTool(mcp.Tool{
		Name:        "get_status",
		Description: "Health check for the memory system",
		InputSchema: mcp.ToolInputSchema{
			Type:       "object",
			Properties: map[string]interface{}{},
			Required:   []string{},
		},
	}, s.handleGetStatus)
}

// Tool handlers

// parseParams converts MCP request arguments to a struct
func parseParams(args interface{}, target interface{}) error {
	data, err := json.Marshal(args)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

func (s *Server) handleAddMemory(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var params struct {
		Content           string   `json:"content"`
		Name              string   `json:"name"`
		Source            string   `json:"source"`
		SourceModel       string   `json:"source_model"`
		SourceDescription string   `json:"source_description"`
		GroupID           string   `json:"group_id"`
		Tags              []string `json:"tags"`
		ValidAt           string   `json:"valid_at"`
		Metadata          string   `json:"metadata"`
	}

	if err := parseParams(request.Params.Arguments, &params); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("invalid parameters: %v", err)), nil
	}

	// Generate embedding with a fresh context (5 second timeout)
	// Using background context to avoid cancellation from MCP request context
	embedCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	emb, err := s.embedder.Generate(embedCtx, params.Content)
	if err != nil {
		// Log error but continue with NULL embedding
		fmt.Fprintf(os.Stderr, "Warning: Failed to generate embedding: %v\n", err)
		emb = nil
	} else {
		fmt.Fprintf(os.Stderr, "Success: Generated embedding with %d dimensions\n", len(emb))
	}

	// Parse valid_at if provided
	var validAt *time.Time
	if params.ValidAt != "" {
		t, err := time.Parse(time.RFC3339, params.ValidAt)
		if err == nil {
			validAt = &t
		}
	}

	// Create episode
	ep := &models.Episode{
		Content:           params.Content,
		Name:              params.Name,
		Source:            params.Source,
		SourceModel:       params.SourceModel,
		SourceDescription: params.SourceDescription,
		GroupID:           params.GroupID,
		Tags:              params.Tags,
		Embedding:         emb,
		EmbeddingModel:    s.embedder.Model(),
		ValidAt:           validAt,
		Metadata:          params.Metadata,
	}

	if err := s.store.InsertEpisode(ctx, ep); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to store episode: %v", err)), nil
	}

	result, _ := json.Marshal(map[string]interface{}{
		"success": true,
		"id":      ep.ID,
		"message": "Episode stored successfully",
	})

	return mcp.NewToolResultText(string(result)), nil
}

func (s *Server) handleSearch(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var params struct {
		Query          string   `json:"query"`
		GroupID        string   `json:"group_id"`
		MaxResults     int      `json:"max_results"`
		Before         string   `json:"before"`
		After          string   `json:"after"`
		Tags           []string `json:"tags"`
		Source         string   `json:"source"`
		IncludeExpired bool     `json:"include_expired"`
		MinSimilarity  float64  `json:"min_similarity"`
		SearchMode     string   `json:"search_mode"`
		SearchAlpha    float64  `json:"search_alpha"`
		TagBoost       float64  `json:"tag_boost"`
	}

	if err := parseParams(request.Params.Arguments, &params); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("invalid parameters: %v", err)), nil
	}

	// Validate search_mode
	if params.SearchMode != "" && params.SearchMode != "vector" && params.SearchMode != "keyword" && params.SearchMode != "hybrid" {
		return mcp.NewToolResultError("search_mode must be 'vector', 'keyword', or 'hybrid'"), nil
	}

	// Validate search_alpha range
	if params.SearchAlpha < 0 || params.SearchAlpha > 1 {
		return mcp.NewToolResultError("search_alpha must be between 0.0 and 1.0"), nil
	}

	// Generate embedding for semantic search (skip for keyword mode)
	var queryEmbedding []float32
	if params.Query != "" && params.SearchMode != "keyword" {
		embedCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		emb, err := s.embedder.Generate(embedCtx, params.Query)
		if err != nil {
			// Log warning but continue without semantic search - will fall back to temporal ordering
			fmt.Fprintf(os.Stderr, "Warning: Failed to generate query embedding: %v\n", err)
		} else {
			queryEmbedding = emb
			fmt.Fprintf(os.Stderr, "Success: Generated query embedding with %d dimensions\n", len(emb))
		}
	}

	// Parse time filters
	var before, after *time.Time
	if params.Before != "" {
		t, err := time.Parse(time.RFC3339, params.Before)
		if err == nil {
			before = &t
		}
	}
	if params.After != "" {
		t, err := time.Parse(time.RFC3339, params.After)
		if err == nil {
			after = &t
		}
	}

	// Build search params
	searchParams := models.SearchParams{
		Query:          params.Query,
		QueryEmbedding: queryEmbedding,
		GroupID:        params.GroupID,
		MaxResults:     params.MaxResults,
		Before:         before,
		After:          after,
		Tags:           params.Tags,
		Source:         params.Source,
		IncludeExpired: params.IncludeExpired,
		MinSimilarity:  params.MinSimilarity,
		SearchMode:     params.SearchMode,
		SearchAlpha:    params.SearchAlpha,
		TagBoost:       params.TagBoost,
	}

	episodes, err := s.store.Search(ctx, searchParams)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("search failed: %v", err)), nil
	}

	result, _ := json.Marshal(episodes)
	return mcp.NewToolResultText(string(result)), nil
}

func (s *Server) handleGetEpisodes(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var params struct {
		GroupID    string `json:"group_id"`
		MaxResults int    `json:"max_results"`
		Before     string `json:"before"`
		After      string `json:"after"`
	}

	if err := parseParams(request.Params.Arguments, &params); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("invalid parameters: %v", err)), nil
	}

	// Parse time filters
	var before, after *time.Time
	if params.Before != "" {
		t, err := time.Parse(time.RFC3339, params.Before)
		if err == nil {
			before = &t
		}
	}
	if params.After != "" {
		t, err := time.Parse(time.RFC3339, params.After)
		if err == nil {
			after = &t
		}
	}

	searchParams := models.SearchParams{
		GroupID:    params.GroupID,
		MaxResults: params.MaxResults,
		Before:     before,
		After:      after,
	}

	episodes, err := s.store.Search(ctx, searchParams)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to get episodes: %v", err)), nil
	}

	result, _ := json.Marshal(episodes)
	return mcp.NewToolResultText(string(result)), nil
}

func (s *Server) handleUpdateEpisode(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var params struct {
		ID        string   `json:"id"`
		Tags      []string `json:"tags"`
		ExpiredAt string   `json:"expired_at"`
		Metadata  string   `json:"metadata"`
	}

	if err := parseParams(request.Params.Arguments, &params); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("invalid parameters: %v", err)), nil
	}

	updateParams := models.UpdateParams{}

	if len(params.Tags) > 0 {
		updateParams.Tags = &params.Tags
	}

	if params.ExpiredAt != "" {
		t, err := time.Parse(time.RFC3339, params.ExpiredAt)
		if err == nil {
			updateParams.ExpiredAt = &t
		}
	}

	if params.Metadata != "" {
		updateParams.Metadata = &params.Metadata
	}

	if err := s.store.UpdateEpisode(ctx, params.ID, updateParams); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to update episode: %v", err)), nil
	}

	result, _ := json.Marshal(map[string]interface{}{
		"success": true,
		"message": "Episode updated successfully",
	})

	return mcp.NewToolResultText(string(result)), nil
}

func (s *Server) handleGetStatus(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	resp := map[string]interface{}{
		"status":          "healthy",
		"version":         "1.0.0",
		"embedding_model": s.embedder.Model(),
	}

	if count, err := s.store.CountEpisodes(ctx); err == nil {
		resp["episode_count"] = count
	}

	// A degraded embedding endpoint silently downgrades search to
	// keyword-only — agents reading status must be able to see it
	if s.embeddingHealth != nil {
		emb := s.embeddingHealth.Status()
		resp["embedding"] = emb
		if emb.Status == "degraded" {
			resp["status"] = "degraded"
			resp["message"] = "embedding endpoint unavailable: vector search degraded to keyword-only"
		}
	}

	if s.snapshots != nil {
		snap := s.snapshots.Status()
		resp["snapshot"] = snap
		if snap.Degraded() {
			resp["status"] = "degraded"
			msg := "database snapshots " + snap.Status + ": " + snap.Error
			if prev, ok := resp["message"].(string); ok {
				msg = prev + "; " + msg
			}
			resp["message"] = msg
		}
	}

	result, _ := json.Marshal(resp)
	return mcp.NewToolResultText(string(result)), nil
}

// Serve starts the MCP server with stdio transport
func (s *Server) Serve() error {
	return server.ServeStdio(s.mcpServer)
}

// GetMCPServer returns the underlying MCP server for use with other transports (e.g., SSE)
func (s *Server) GetMCPServer() *server.MCPServer {
	return s.mcpServer
}
