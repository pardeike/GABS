package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pardeike/gabs/internal/bloodaccel"
	"github.com/pardeike/gabs/internal/config"
	"github.com/pardeike/gabs/internal/gabp"
)

const attentionRefreshTimeout = 2 * time.Second

var errAttentionDrainTimeout = errors.New("timed out draining pending GABP attention events")

var attentionGateBypassTags = map[string]struct{}{
	"attention-bypass": {},
	"attention_bypass": {},
	"diagnostic":       {},
	"diagnostics":      {},
	"health":           {},
	"lifecycle":        {},
	"observation":      {},
	"read-only":        {},
	"read_only":        {},
	"status":           {},
	"telemetry":        {},
}

var attentionGateBypassNameTokens = map[string]struct{}{
	"attention":   {},
	"diagnostic":  {},
	"diagnostics": {},
	"health":      {},
	"idle":        {},
	"journal":     {},
	"log":         {},
	"logs":        {},
	"operation":   {},
	"operations":  {},
	"ping":        {},
	"ready":       {},
	"status":      {},
	"telemetry":   {},
}

type gameAttentionState struct {
	Supported         bool
	EventsSubscribed  bool
	EventEpoch        uint64
	EventDecodeFailed bool
	Current           *gabp.AttentionItem
	LastUpdatedAt     time.Time
}

func cloneAttentionItem(item *gabp.AttentionItem) *gabp.AttentionItem {
	if item == nil {
		return nil
	}

	return item.Clone()
}

func (s *Server) setGameAttentionSupport(gameID string, supported bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setGameAttentionSupportLocked(gameID, supported)
}

func (s *Server) setGameAttentionSupportLocked(gameID string, supported bool) {
	state := s.gabpAttention[gameID]
	if state == nil {
		state = &gameAttentionState{}
		s.gabpAttention[gameID] = state
	}
	state.Supported = supported
	if !supported {
		state.Current = nil
		state.EventsSubscribed = false
	}
	state.LastUpdatedAt = time.Now().UTC()
}

func (s *Server) setGameAttentionCurrent(gameID string, attention *gabp.AttentionItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setGameAttentionCurrentLocked(gameID, attention)
}

func (s *Server) setGameAttentionCurrentLocked(gameID string, attention *gabp.AttentionItem) {
	state := s.gabpAttention[gameID]
	if state == nil {
		state = &gameAttentionState{}
		s.gabpAttention[gameID] = state
	}

	state.Supported = true
	state.Current = cloneAttentionItem(attention)
	state.LastUpdatedAt = time.Now().UTC()
}

func (s *Server) attentionEventEpoch(gameID string) uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if state := s.gabpAttention[gameID]; state != nil {
		return state.EventEpoch
	}
	return 0
}

func (s *Server) attentionRPCLock(gameID string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attentionRPCMu == nil {
		s.attentionRPCMu = make(map[string]*sync.Mutex)
	}
	mu := s.attentionRPCMu[gameID]
	if mu == nil {
		mu = &sync.Mutex{}
		s.attentionRPCMu[gameID] = mu
	}
	return mu
}

// setGameAttentionCurrentIfEpoch commits an RPC-fetched attention snapshot
// (from attention/current or attention/ack) only if client is still current
// and no push event advanced EventEpoch while the RPC was in flight.
// Callers must hold s.attentionRPCLock(gameID) so concurrent attention RPCs
// for the same game never interleave. Returns the authoritative current
// attention item after the check.
func (s *Server) setGameAttentionCurrentIfEpoch(gameID string, client *gabp.Client, expectedEpoch uint64, attention *gabp.AttentionItem) *gabp.AttentionItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	if client != nil && s.gabpClients[gameID] != client {
		return nil
	}
	state := s.gabpAttention[gameID]
	if state != nil && state.EventEpoch != expectedEpoch {
		return cloneAttentionItem(state.Current)
	}
	s.setGameAttentionCurrentLocked(gameID, attention)
	return cloneAttentionItem(attention)
}

func (s *Server) acknowledgeAttention(gameID string, client *gabp.Client, attentionID string, timeout time.Duration) (*gabp.AttentionAckResult, error) {
	rpcMu := s.attentionRPCLock(gameID)
	rpcMu.Lock()
	defer rpcMu.Unlock()

	if !client.DrainEvents(attentionRefreshTimeout) {
		s.log.Warnw("timed out draining GABP attention events before ack", "gameId", gameID, "attentionId", attentionID)
	}
	epochBefore := s.attentionEventEpoch(gameID)
	result, err := client.AcknowledgeAttentionWithTimeout(attentionID, timeout)
	if err != nil {
		return nil, err
	}
	if !client.DrainEvents(attentionRefreshTimeout) {
		s.log.Warnw("timed out draining GABP attention events after ack; preserving cached attention state", "gameId", gameID, "attentionId", attentionID)
		return result, nil
	}
	if result.Acknowledged || result.CurrentAttention != nil {
		s.setGameAttentionCurrentIfEpoch(gameID, client, epochBefore, result.CurrentAttention)
	}
	return result, nil
}

func (s *Server) clearGameAttentionState(gameID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearGameAttentionStateLocked(gameID)
}

func (s *Server) clearGameAttentionStateLocked(gameID string) {
	delete(s.gabpAttention, gameID)
}

func (s *Server) getCurrentBlockingAttention(gameID string) *gabp.AttentionItem {
	s.mu.RLock()
	defer s.mu.RUnlock()

	state := s.gabpAttention[gameID]
	if state == nil || state.Current == nil {
		return nil
	}

	if state.Current.Blocking && !strings.EqualFold(state.Current.State, "cleared") {
		return cloneAttentionItem(state.Current)
	}

	return nil
}

func (s *Server) setupGABPAttention(gameID string, client *gabp.Client, timeout time.Duration) {
	if client == nil {
		s.clearGameAttentionState(gameID)
		return
	}

	s.mu.Lock()
	if s.gabpClients[gameID] != client {
		s.mu.Unlock()
		return
	}
	if !client.SupportsAttention() {
		s.setGameAttentionSupportLocked(gameID, false)
		s.mu.Unlock()
		return
	}
	state := s.gabpAttention[gameID]
	if state == nil {
		state = &gameAttentionState{}
		s.gabpAttention[gameID] = state
	}
	state.Supported = true
	state.EventsSubscribed = false
	state.EventDecodeFailed = false
	state.LastUpdatedAt = time.Now().UTC()
	s.mu.Unlock()

	// Subscribe to attention lifecycle events FIRST, then fetch the initial
	// snapshot so no item opened in the gap between query and subscribe can be
	// missed. Only mark EventsSubscribed=true when BOTH subscribe and the
	// authoritative initial snapshot succeed for this still-current client.
	channels := gabp.AttentionChannels(client.GetCapabilities())
	subscribedAll := false
	if len(channels) > 0 {
		if err := client.SubscribeEventsWithTimeout(channels, func(channel string, seq int, payload interface{}) {
			s.handleGABPAttentionEventForClient(gameID, client, channel, seq, payload)
		}, timeout); err != nil {
			s.log.Warnw("failed to subscribe to GABP attention events", "gameId", gameID, "error", err)
		} else {
			subscribedAll = hasAllAttentionLifecycleChannels(channels)
		}
	}

	// Serialize attention RPCs for this game so setup cannot interleave with
	// refreshCurrentAttention or acknowledgeAttention. Capture EventEpoch right
	// before querying attention/current so events that arrived during subscribe
	// do not cause setup to discard the snapshot.
	rpcMu := s.attentionRPCLock(gameID)
	rpcMu.Lock()
	defer rpcMu.Unlock()

	preDrained := client.DrainEvents(timeout)
	epochBefore := s.attentionEventEpoch(gameID)
	current, err := client.GetCurrentAttentionWithTimeout(timeout)
	if err != nil {
		s.log.Warnw("failed to query current attention state during setup", "gameId", gameID, "error", err)
		return
	}
	postDrained := client.DrainEvents(timeout)
	if !preDrained || !postDrained {
		s.log.Warnw("timed out draining GABP attention events during setup; leaving attention gate in polling mode", "gameId", gameID)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gabpClients[gameID] != client {
		return
	}
	st := s.gabpAttention[gameID]
	if st == nil {
		st = &gameAttentionState{Supported: true}
		s.gabpAttention[gameID] = st
	}
	// If any push event arrived while GetCurrentAttentionWithTimeout was in
	// flight (or events failed to drain), keep the event-driven state instead
	// of overwriting it with the snapshot.
	if postDrained && st.EventEpoch == epochBefore {
		s.setGameAttentionCurrentLocked(gameID, current)
	}
	if subscribedAll && !st.EventDecodeFailed && preDrained && postDrained {
		st.EventsSubscribed = true
	}
}

func hasAllAttentionLifecycleChannels(channels []string) bool {
	var opened, updated, cleared bool
	for _, ch := range channels {
		switch ch {
		case gabp.AttentionOpenedChannel:
			opened = true
		case gabp.AttentionUpdatedChannel:
			updated = true
		case gabp.AttentionClearedChannel:
			cleared = true
		}
	}
	return opened && updated && cleared
}

func (s *Server) isAttentionEventSubscribed(gameID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	state := s.gabpAttention[gameID]
	return state != nil && state.EventsSubscribed
}

func (s *Server) handleGABPAttentionEventForClient(gameID string, client *gabp.Client, channel string, seq int, payload interface{}) {
	switch channel {
	case gabp.AttentionOpenedChannel, gabp.AttentionUpdatedChannel, gabp.AttentionClearedChannel:
	default:
		return
	}

	attention, err := decodeAttentionPayload(payload)
	if err != nil {
		s.log.Warnw("failed to decode GABP attention payload", "gameId", gameID, "channel", channel, "seq", seq, "error", err)
		s.mu.Lock()
		if s.gabpClients[gameID] == client {
			st := s.gabpAttention[gameID]
			if st == nil {
				st = &gameAttentionState{Supported: true}
				s.gabpAttention[gameID] = st
			}
			st.EventDecodeFailed = true
			st.EventsSubscribed = false
		}
		s.mu.Unlock()
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gabpClients[gameID] != client {
		return
	}
	state := s.gabpAttention[gameID]
	if state == nil {
		state = &gameAttentionState{Supported: true}
		s.gabpAttention[gameID] = state
	}
	state.EventEpoch++

	// GABP Client dispatches events strictly in TCP arrival order, so opened,
	// updated, and cleared transitions are applied in wire order.
	switch channel {
	case gabp.AttentionOpenedChannel, gabp.AttentionUpdatedChannel:
		state.Supported = true
		state.Current = cloneAttentionItem(attention)
		state.LastUpdatedAt = time.Now().UTC()
	case gabp.AttentionClearedChannel:
		if state.Current == nil || attention == nil || strings.TrimSpace(attention.AttentionID) == "" || state.Current.AttentionID == attention.AttentionID {
			state.Current = nil
		}
		state.Supported = true
		state.LastUpdatedAt = time.Now().UTC()
	}

	s.log.Debugw("updated attention state from GABP event", "gameId", gameID, "channel", channel, "seq", seq)
}

func decodeAttentionPayload(payload interface{}) (*gabp.AttentionItem, error) {
	if payload == nil {
		return nil, nil
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	var attention gabp.AttentionItem
	if err := json.Unmarshal(data, &attention); err != nil {
		return nil, err
	}

	return &attention, nil
}

func (s *Server) refreshCurrentAttention(gameID string, client *gabp.Client, timeout time.Duration) (*gabp.AttentionItem, error) {
	if client == nil {
		return nil, fmt.Errorf("GABP client for game '%s' is not available", gameID)
	}

	if !client.SupportsAttention() {
		s.setGameAttentionSupport(gameID, false)
		return nil, nil
	}

	rpcMu := s.attentionRPCLock(gameID)
	rpcMu.Lock()
	defer rpcMu.Unlock()

	preDrained := client.DrainEvents(timeout)
	if !preDrained {
		s.log.Warnw("timed out draining GABP attention events before refresh", "gameId", gameID)
	}
	epochBefore := s.attentionEventEpoch(gameID)
	current, err := client.GetCurrentAttentionWithTimeout(timeout)
	if err != nil {
		if strings.Contains(err.Error(), "attention/current") || strings.Contains(err.Error(), "GABP error 32601") {
			s.setGameAttentionSupport(gameID, false)
		}
		if cached := s.getCurrentBlockingAttention(gameID); cached != nil {
			return cached, err
		}
		if !preDrained {
			return nil, fmt.Errorf("%w: %v", errAttentionDrainTimeout, err)
		}
		return nil, err
	}
	if !client.DrainEvents(timeout) {
		s.log.Warnw("timed out draining GABP attention events after refresh; preserving cached attention state", "gameId", gameID)
		if cached := s.getCurrentBlockingAttention(gameID); cached != nil {
			return cached, nil
		}
		if current != nil && current.Blocking && !strings.EqualFold(current.State, "cleared") {
			return current, nil
		}
		return nil, errAttentionDrainTimeout
	}

	authoritative := s.setGameAttentionCurrentIfEpoch(gameID, client, epochBefore, current)
	return authoritative, nil
}

func buildAttentionUnverifiedToolResult(gameID string, exposedToolName string) *ToolResult {
	return &ToolResult{
		Content: []Content{{
			Type: "text",
			Text: fmt.Sprintf("Blocked '%s' for game '%s': timed out draining pending GABP attention events. Retry or check games_status before calling game tools.", exposedToolName, gameID),
		}},
		IsError: true,
		StructuredContent: map[string]interface{}{
			"error":    "attention_state_unverified",
			"code":     "attention_state_unverified",
			"gameId":   gameID,
			"tool":     exposedToolName,
			"blocked":  true,
			"executed": false,
		},
	}
}

func (s *Server) enforceAttentionGate(gameID string, exposedToolName string, client *gabp.Client) *ToolResult {
	if client == nil || !client.SupportsAttention() {
		return nil
	}

	// Drain any already-queued wire events BEFORE checking EventsSubscribed so
	// a queued malformed event that disables push mode is observed before we
	// decide whether cached state can be trusted. If draining times out, fail
	// closed so a pending blocking event cannot be bypassed.
	if !client.DrainEvents(attentionRefreshTimeout) {
		s.log.Warnw("timed out draining GABP attention events before gate check; blocking tool call", "gameId", gameID, "tool", exposedToolName)
		if cached := s.getCurrentBlockingAttention(gameID); cached != nil {
			return buildAttentionBlockedToolResult(gameID, exposedToolName, cached)
		}
		return buildAttentionUnverifiedToolResult(gameID, exposedToolName)
	}

	var current *gabp.AttentionItem
	if s.isAttentionEventSubscribed(gameID) {
		// Push events keep gabpAttention up to date; avoid an RPC per call.
		current = s.getCurrentBlockingAttention(gameID)
	} else {
		var err error
		current, err = s.refreshCurrentAttention(gameID, client, attentionRefreshTimeout)
		if err != nil {
			s.log.Warnw("failed to refresh current attention state before tool dispatch", "gameId", gameID, "tool", exposedToolName, "error", err)
		}
		if current == nil {
			current = s.getCurrentBlockingAttention(gameID)
		}
		if current == nil && errors.Is(err, errAttentionDrainTimeout) {
			return buildAttentionUnverifiedToolResult(gameID, exposedToolName)
		}
	}
	if current == nil || !current.Blocking || strings.EqualFold(current.State, "cleared") {
		return nil
	}

	return buildAttentionBlockedToolResult(gameID, exposedToolName, current)
}

func shouldBypassAttentionGateForTool(tool Tool, toolNames ...string) bool {
	for _, tag := range toolMetaStringSlice(tool, toolMetaTags) {
		if isAttentionBypassTag(tag) {
			return true
		}
	}

	return shouldBypassAttentionGate(toolNames...)
}

func (s *Server) shouldBypassAttentionGateForRequest(gameID string, toolNames ...string) bool {
	if shouldBypassAttentionGate(toolNames...) {
		return true
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, trackedToolName := range s.gameTools[gameID] {
		handler, exists := s.tools[trackedToolName]
		if !exists {
			continue
		}
		for _, toolName := range toolNames {
			if toolMatchesRequestedName(gameID, handler.Tool, toolName) ||
				canonicalGABPToolName(toolName) == canonicalGABPToolName(gabpToolNameFromTool(gameID, handler.Tool)) {
				if shouldBypassAttentionGateForTool(handler.Tool, toolName) {
					return true
				}
			}
		}
	}

	return false
}

func isAttentionBypassTag(tag string) bool {
	if bypass, ok := bloodaccel.IsAttentionBypassTag(tag); ok {
		return bypass
	}
	normalized := normalizeAttentionPolicyToken(tag)
	_, ok := attentionGateBypassTags[normalized]
	return ok
}

func shouldBypassAttentionGate(toolNames ...string) bool {
	if bloodaccel.Available() {
		for _, toolName := range toolNames {
			if bypass, ok := bloodaccel.ShouldBypassAttentionName(toolName); ok {
				if bypass {
					return true
				}
				continue
			}
			normalized := strings.TrimSpace(toolName)
			if normalized == "" {
				continue
			}
			for _, token := range attentionPolicyTokens(normalized) {
				if _, ok := attentionGateBypassNameTokens[token]; ok {
					return true
				}
			}
		}
		return false
	}

	for _, toolName := range toolNames {
		normalized := strings.TrimSpace(toolName)
		if normalized == "" {
			continue
		}
		for _, token := range attentionPolicyTokens(normalized) {
			if _, ok := attentionGateBypassNameTokens[token]; ok {
				return true
			}
		}
	}

	return false
}

func attentionPolicyTokens(name string) []string {
	parts := strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		switch r {
		case '/', '.', '_', '-', ':', ' ':
			return true
		default:
			return false
		}
	})

	tokens := make([]string, 0, len(parts))
	for _, part := range parts {
		normalized := normalizeAttentionPolicyToken(part)
		if normalized != "" {
			tokens = append(tokens, normalized)
		}
	}
	return tokens
}

func normalizeAttentionPolicyToken(value string) string {
	return strings.Trim(strings.ReplaceAll(strings.ToLower(strings.TrimSpace(value)), "-", "_"), "_")
}

func buildAttentionBlockedToolResult(gameID string, toolName string, attention *gabp.AttentionItem) *ToolResult {
	summary := ""
	ackArgs := map[string]interface{}{"gameId": gameID}
	if attention != nil {
		if strings.TrimSpace(attention.Summary) != "" {
			summary = fmt.Sprintf(" Summary: %s.", attention.Summary)
		}
		if strings.TrimSpace(attention.AttentionID) != "" {
			ackArgs["attentionId"] = attention.AttentionID
		}
	}

	return &ToolResult{
		Content: []Content{{
			Type: "text",
			Text: fmt.Sprintf("Blocked %q on %q: open attention requires acknowledgement.%s Acknowledge with games_ack_attention (or pass ackAttentionId on games_call_tool), then retry.", toolName, gameID, summary),
		}},
		StructuredContent: map[string]interface{}{
			"executed":  false,
			"status":    "blocked_by_attention",
			"gameId":    gameID,
			"tool":      toolName,
			"attention": attention,
			"nextActions": []map[string]interface{}{
				mcpNextAction("games_ack_attention", ackArgs, "Acknowledge this attention item before retrying."),
			},
		},
		IsError: true,
	}
}

func (s *Server) resolveAttentionClient(gamesConfig *config.GamesConfig, requestedGame string, hasGameID bool) (*config.GameConfig, *gabp.Client, *ToolResult) {
	if hasGameID {
		game, exists := s.resolveGameId(gamesConfig, requestedGame)
		if !exists {
			return nil, nil, &ToolResult{
				Content: []Content{{Type: "text", Text: fmt.Sprintf("Game '%s' not found. Use games_list to see available games.", requestedGame)}},
				IsError: true,
			}
		}

		s.mu.RLock()
		client, connected := s.gabpClients[game.ID]
		s.mu.RUnlock()
		if !connected || !client.IsConnected() {
			disconnectNote := s.describeLastGABPDisconnect(game.ID)
			if disconnectNote != "" {
				disconnectNote = " " + disconnectNote
			}
			return nil, nil, &ToolResult{
				Content: []Content{{Type: "text", Text: fmt.Sprintf("Game '%s' is not connected via GABP. Use games_status to verify whether it is still running, then use games_connect or games_start as appropriate.%s", game.ID, disconnectNote)}},
				IsError: true,
			}
		}

		return game, client, nil
	}

	s.mu.RLock()
	connectedGameIDs := make([]string, 0, len(s.gabpClients))
	for gameID, client := range s.gabpClients {
		if client != nil && client.IsConnected() {
			connectedGameIDs = append(connectedGameIDs, gameID)
		}
	}
	s.mu.RUnlock()

	sort.Strings(connectedGameIDs)
	switch len(connectedGameIDs) {
	case 0:
		return nil, nil, &ToolResult{
			Content: []Content{{Type: "text", Text: "No games are currently connected via GABP. Use games_status, games_start, or games_connect first."}},
			IsError: true,
		}
	case 1:
		gameID := connectedGameIDs[0]
		game, exists := gamesConfig.GetGame(gameID)
		if !exists {
			return nil, nil, &ToolResult{
				Content: []Content{{Type: "text", Text: fmt.Sprintf("Game '%s' is connected via GABP but is not present in the loaded game configuration.", gameID)}},
				IsError: true,
			}
		}

		s.mu.RLock()
		client := s.gabpClients[gameID]
		s.mu.RUnlock()
		return game, client, nil
	default:
		return nil, nil, &ToolResult{
			Content: []Content{{Type: "text", Text: fmt.Sprintf("Multiple games are connected via GABP (%s). Include gameId to select one.", strings.Join(connectedGameIDs, ", "))}},
			IsError: true,
		}
	}
}
