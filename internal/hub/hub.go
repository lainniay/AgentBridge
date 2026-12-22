package hub

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lainniay/AgentBridge/internal/blackboard"
)

var (
	ErrRoomNotFound        = errors.New("room not found")
	ErrParticipantNotFound = errors.New("participant not found")
	ErrAlreadyBound        = errors.New("session already bound")
	ErrInvalid             = errors.New("invalid room or participant parameters")
)

type Participant struct {
	ID              string    `json:"id"`
	Provider        string    `json:"provider"`
	SessionID       string    `json:"session_id"`
	ReadCursor      uint64    `json:"read_cursor"`
	CaptureSince    time.Time `json:"capture_since"`
	LastNoticeTurn  string    `json:"last_notice_turn,omitempty"`
	LastNoticeSteps int       `json:"last_notice_steps,omitempty"`
	TranscriptPath  string    `json:"transcript_path,omitempty"`
	SyncedSize      int64     `json:"synced_size,omitempty"`
	SyncedModNano   int64     `json:"synced_mod_nano,omitempty"`
}

type Room struct {
	ID           string        `json:"id"`
	Workspace    string        `json:"workspace"`
	Participants []Participant `json:"participants"`
}

func (r Room) clone() Room {
	r.Participants = slices.Clone(r.Participants)
	return r
}

func (r Room) participantIndex(id string) int {
	return slices.IndexFunc(r.Participants, func(p Participant) bool {
		return p.ID == id
	})
}

type Binding struct {
	Provider     string
	SessionID    string
	Backfill     []blackboard.Entry
	CaptureSince time.Time
}

type Status struct {
	Bound       bool           `json:"bound"`
	Room        *Room          `json:"room,omitempty"`
	Participant *Participant   `json:"participant,omitempty"`
	Unread      map[string]int `json:"unread,omitempty"`
	Handoff     string         `json:"handoff,omitempty"`
}

type ReadOptions struct {
	Mode      string `json:"mode"`
	Limit     int    `json:"limit"`
	MaxChars  int    `json:"max_chars"`
	Peek      bool   `json:"peek"`
	AfterSeq  uint64 `json:"after_seq"`
	BeforeSeq uint64 `json:"before_seq"`
}

type ReadResult struct {
	Bound     bool               `json:"bound"`
	RoomID    string             `json:"room_id,omitempty"`
	Entries   []blackboard.Entry `json:"entries,omitempty"`
	Path      string             `json:"path,omitempty"`
	Cursor    uint64             `json:"cursor,omitempty"`
	LatestSeq uint64             `json:"latest_seq,omitempty"`
	HasMore   bool               `json:"has_more,omitempty"`
}

type Hub struct {
	mu        sync.Mutex
	home      string
	roomsDir  string
	state     string
	stateInfo fs.FileInfo
	rooms     map[string]Room
	boards    map[string]*blackboard.Store
	boardInfo map[string]fs.FileInfo
}

type storedState struct {
	Rooms []Room `json:"rooms"`
}

// HomeDir resolves the AgentBridge data directory, preferring an explicit
// override, then AGENTBRIDGE_HOME, then legacy AGENTBRIDGE_STATE_DIR, then ~/.agentbridge.
func HomeDir(override string) (string, error) {
	dir := strings.TrimSpace(override)
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv("AGENTBRIDGE_HOME"))
	}
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv("AGENTBRIDGE_STATE_DIR"))
	}
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".agentbridge")
	}
	return filepath.Abs(dir)
}

func Open(homeDir string) (*Hub, error) {
	dir, err := HomeDir(homeDir)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "state.json")
	h := &Hub{
		home:      dir,
		roomsDir:  filepath.Join(dir, "rooms"),
		state:     path,
		rooms:     make(map[string]Room),
		boards:    make(map[string]*blackboard.Store),
		boardInfo: make(map[string]fs.FileInfo),
	}
	if err := h.withLock(false, func() error { return nil }); err != nil {
		return nil, err
	}
	return h, nil
}

func (h *Hub) withLock(create bool, fn func() error) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if !create {
		if _, err := os.Stat(h.state); errors.Is(err, os.ErrNotExist) {
			h.resetLocked()
			return fn()
		}
	}
	if err := os.MkdirAll(h.home, 0o700); err != nil {
		return err
	}
	unlock, err := acquireFileLock(h.home)
	if err != nil {
		return err
	}
	defer unlock()
	if err := h.reloadLocked(); err != nil {
		return err
	}
	return fn()
}

func (h *Hub) resetLocked() {
	if h.stateInfo != nil || len(h.rooms) > 0 || len(h.boards) > 0 {
		h.stateInfo = nil
		h.rooms = make(map[string]Room)
		h.boards = make(map[string]*blackboard.Store)
		h.boardInfo = make(map[string]fs.FileInfo)
	}
}

func (h *Hub) reloadLocked() error {
	info, err := os.Stat(h.state)
	if errors.Is(err, os.ErrNotExist) {
		h.resetLocked()
		return nil
	}
	if err != nil {
		return err
	}
	if h.stateInfo != nil && os.SameFile(h.stateInfo, info) &&
		info.Size() == h.stateInfo.Size() && info.ModTime().Equal(h.stateInfo.ModTime()) {
		return nil
	}
	data, err := os.ReadFile(h.state)
	if errors.Is(err, os.ErrNotExist) {
		h.resetLocked()
		return nil
	}
	if err != nil {
		return err
	}
	var state storedState
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("decode state: %w", err)
	}
	rooms := make(map[string]Room, len(state.Rooms))
	for _, room := range state.Rooms {
		if len(room.Participants) == 0 {
			continue
		}
		room.Workspace, err = workspacePath(room.Workspace)
		if err != nil {
			return fmt.Errorf("decode room %q workspace: %w", room.ID, err)
		}
		rooms[room.ID] = room
	}
	h.rooms = rooms
	h.stateInfo = info
	return nil
}

func (h *Hub) Home() string     { return h.home }
func (h *Hub) RoomsDir() string { return h.roomsDir }

func (h *Hub) BindRoom(workspace string, bindings []Binding) (Room, error) {
	workspace, err := existingWorkspace(workspace)
	if err != nil {
		return Room{}, err
	}
	id, err := newID("rm_")
	if err != nil {
		return Room{}, err
	}
	var room Room
	err = h.withLock(true, func() error {
		var joinErr error
		room, joinErr = h.join(Room{ID: id, Workspace: workspace}, bindings, true)
		return joinErr
	})
	return room, err
}

func (h *Hub) JoinRoom(roomID string, bindings []Binding) (Room, error) {
	var joined Room
	err := h.withLock(true, func() error {
		room, ok := h.rooms[roomID]
		if !ok {
			return ErrRoomNotFound
		}
		var joinErr error
		joined, joinErr = h.join(room.clone(), bindings, false)
		return joinErr
	})
	return joined, err
}

func (h *Hub) join(room Room, bindings []Binding, newRoom bool) (Room, error) {
	if len(bindings) == 0 {
		return Room{}, fmt.Errorf("%w: at least one binding is required", ErrInvalid)
	}
	var history []blackboard.Entry
	type identity struct{ provider, sessionID string }
	batch := make(map[identity]bool, len(bindings))
	now := time.Now().UTC()
	for _, binding := range bindings {
		if !blackboard.ValidProvider(binding.Provider) || strings.TrimSpace(binding.SessionID) == "" {
			return Room{}, fmt.Errorf("%w: provider and session ID are required", ErrInvalid)
		}
		key := identity{binding.Provider, binding.SessionID}
		_, _, bound := h.resolve("", binding.Provider, binding.SessionID)
		if bound || batch[key] {
			return Room{}, ErrAlreadyBound
		}
		batch[key] = true
		id, err := newID("p_")
		if err != nil {
			return Room{}, err
		}
		p := Participant{ID: id, Provider: binding.Provider, SessionID: binding.SessionID, CaptureSince: binding.CaptureSince}
		if p.CaptureSince.IsZero() {
			p.CaptureSince = now
		}
		room.Participants = append(room.Participants, p)
		for _, entry := range binding.Backfill {
			entry.Provider = p.Provider
			entry.ParticipantID = p.ID
			if entry.TS.IsZero() {
				entry.TS = now
			}
			history = append(history, entry)
		}
	}
	slices.SortStableFunc(history, func(a, b blackboard.Entry) int { return a.TS.Compare(b.TS) })
	board, err := h.board(room)
	if err != nil {
		return Room{}, err
	}
	err = board.AppendBatch(history, func() error { return h.save(room) })
	if err != nil {
		if newRoom {
			delete(h.boards, room.ID)
			delete(h.boardInfo, room.ID)
			err = errors.Join(err, board.DiscardEmpty())
		}
		return Room{}, err
	}
	h.refreshBoardInfo(room.ID)
	h.rooms[room.ID] = room
	return room.clone(), nil
}

func (h *Hub) DetachRoom(roomIDOrPrefix string) (Room, error) {
	var removed Room
	err := h.withLock(false, func() error {
		room, err := h.resolveRoomPrefixLocked(roomIDOrPrefix)
		if err != nil {
			return err
		}
		if err := h.saveWithout(room.ID); err != nil {
			return err
		}
		delete(h.rooms, room.ID)
		delete(h.boards, room.ID)
		delete(h.boardInfo, room.ID)
		removed = room.clone()
		return nil
	})
	return removed, err
}

func (h *Hub) DetachParticipant(roomID, participantID string) error {
	return h.detachParticipant(roomID, participantID, false)
}

// UnbindParticipant also detaches the other member of a one-to-one room.
func (h *Hub) UnbindParticipant(roomID, participantID string) error {
	return h.detachParticipant(roomID, participantID, true)
}

func (h *Hub) detachParticipant(roomID, participantID string, detachCompanion bool) error {
	return h.withLock(false, func() error {
		room, err := h.resolveRoomPrefixLocked(roomID)
		if err != nil {
			return err
		}
		index, err := resolveParticipantPrefix(room, participantID)
		if err != nil {
			return err
		}
		if detachCompanion && len(room.Participants) <= 2 {
			room.Participants = []Participant{}
		} else {
			room = room.clone()
			room.Participants = slices.Delete(room.Participants, index, index+1)
		}
		if len(room.Participants) == 0 {
			if err := h.saveWithout(room.ID); err != nil {
				return err
			}
			delete(h.rooms, room.ID)
			delete(h.boards, room.ID)
			delete(h.boardInfo, room.ID)
			return nil
		}
		if err := h.save(room); err != nil {
			return err
		}
		h.rooms[room.ID] = room
		return nil
	})
}

func (h *Hub) resolveRoomPrefixLocked(idOrPrefix string) (Room, error) {
	if room, ok := h.rooms[idOrPrefix]; ok {
		return room, nil
	}
	if strings.TrimSpace(idOrPrefix) == "" {
		return Room{}, ErrRoomNotFound
	}
	var match Room
	found := false
	for id, room := range h.rooms {
		if strings.HasPrefix(id, idOrPrefix) {
			if found {
				return Room{}, fmt.Errorf("%w: ambiguous room prefix %q", ErrInvalid, idOrPrefix)
			}
			match = room
			found = true
		}
	}
	if !found {
		return Room{}, ErrRoomNotFound
	}
	return match, nil
}

func resolveParticipantPrefix(room Room, idOrPrefix string) (int, error) {
	if idx := room.participantIndex(idOrPrefix); idx >= 0 {
		return idx, nil
	}
	if strings.TrimSpace(idOrPrefix) == "" {
		return -1, ErrParticipantNotFound
	}
	matched := -1
	for i, p := range room.Participants {
		if strings.HasPrefix(p.ID, idOrPrefix) {
			if matched >= 0 {
				return -1, fmt.Errorf("%w: ambiguous participant prefix %q", ErrInvalid, idOrPrefix)
			}
			matched = i
		}
	}
	if matched < 0 {
		return -1, ErrParticipantNotFound
	}
	return matched, nil
}

func (h *Hub) PruneRooms(workspace string, sessionExists func(provider, sessionID string) bool) ([]Room, error) {
	if workspace != "" {
		var err error
		workspace, err = workspacePath(workspace)
		if err != nil {
			return nil, err
		}
	}
	var pruned []Room
	err := h.withLock(false, func() error {
		if len(h.rooms) == 0 {
			return nil
		}
		rooms := h.roomsWith(Room{}, "")
		kept := make([]Room, 0, len(rooms))
		changed := false
		for _, room := range rooms {
			if workspace != "" && room.Workspace != workspace {
				kept = append(kept, room)
				continue
			}
			live := make([]Participant, 0, len(room.Participants))
			for _, p := range room.Participants {
				if sessionExists(p.Provider, p.SessionID) {
					live = append(live, p)
				}
			}
			if len(live) == 0 || (len(room.Participants) == 2 && len(live) < 2) {
				pruned = append(pruned, room.clone())
				changed = true
				continue
			}
			if len(live) != len(room.Participants) {
				room.Participants = live
				changed = true
			}
			kept = append(kept, room)
		}
		if !changed {
			return nil
		}
		if err := h.writeState(kept); err != nil {
			return err
		}
		next := make(map[string]Room, len(kept))
		for _, r := range kept {
			next[r.ID] = r
		}
		h.rooms = next
		for _, r := range pruned {
			delete(h.boards, r.ID)
			delete(h.boardInfo, r.ID)
		}
		return nil
	})
	return pruned, err
}

func (h *Hub) RecordNotice(roomID, participantID, turnID string, steps int) (bool, error) {
	var shouldNotify bool
	err := h.withLock(false, func() error {
		room, exists := h.rooms[roomID]
		if !exists {
			return nil
		}
		index := room.participantIndex(participantID)
		if index < 0 {
			return nil
		}
		p := room.Participants[index]
		if p.LastNoticeTurn != "" && turnID != "" {
			if p.LastNoticeTurn == turnID {
				return nil
			}
		} else if p.LastNoticeSteps > 0 && p.LastNoticeSteps == steps {
			return nil
		}
		shouldNotify = true
		if turnID != "" || steps > 0 {
			room = room.clone()
			room.Participants[index].LastNoticeTurn = turnID
			room.Participants[index].LastNoticeSteps = steps
			if err := h.save(room); err != nil {
				return err
			}
			h.rooms[room.ID] = room
		}
		return nil
	})
	return shouldNotify, err
}

func (h *Hub) UpdateSyncState(roomID, participantID, transcriptPath string, size, modNano int64) error {
	return h.withLock(false, func() error {
		room, exists := h.rooms[roomID]
		if !exists {
			return nil
		}
		index := room.participantIndex(participantID)
		if index < 0 {
			return nil
		}
		p := room.Participants[index]
		if p.TranscriptPath == transcriptPath && p.SyncedSize == size && p.SyncedModNano == modNano {
			return nil
		}
		room = room.clone()
		room.Participants[index].TranscriptPath = transcriptPath
		room.Participants[index].SyncedSize = size
		room.Participants[index].SyncedModNano = modNano
		if err := h.save(room); err != nil {
			return err
		}
		h.rooms[room.ID] = room
		return nil
	})
}

func (h *Hub) IngestEntry(roomID, participantID string, entry blackboard.Entry) error {
	return h.IngestEntries(roomID, participantID, []blackboard.Entry{entry})
}

// IngestEntries commits the records collected together at a native turn boundary.
func (h *Hub) IngestEntries(roomID, participantID string, entries []blackboard.Entry) error {
	return h.withLock(true, func() error {
		room, exists := h.rooms[roomID]
		if !exists {
			return ErrRoomNotFound
		}
		index := room.participantIndex(participantID)
		if index < 0 {
			return ErrParticipantNotFound
		}
		board, err := h.board(room)
		if err != nil {
			return err
		}
		batch := slices.Clone(entries)
		for i := range batch {
			batch[i].ParticipantID = participantID
			batch[i].Provider = room.Participants[index].Provider
		}
		if err := board.AppendBatch(batch, nil); err != nil {
			return err
		}
		h.refreshBoardInfo(room.ID)
		return nil
	})
}

func (h *Hub) Rooms(workspace string) []Room {
	if workspace != "" {
		var err error
		workspace, err = workspacePath(workspace)
		if err != nil {
			return []Room{}
		}
	}
	var rooms []Room
	_ = h.withLock(false, func() error {
		rooms = h.roomsWith(Room{}, "")
		return nil
	})
	if workspace == "" {
		return rooms
	}
	return slices.DeleteFunc(rooms, func(room Room) bool { return room.Workspace != workspace })
}

func (h *Hub) Resolve(workspace, provider, sessionID string) (Room, Participant, bool) {
	if workspace == "" && sessionID == "" {
		return Room{}, Participant{}, false
	}
	if workspace != "" {
		var err error
		workspace, err = workspacePath(workspace)
		if err != nil {
			return Room{}, Participant{}, false
		}
	}
	var foundRoom Room
	var found Participant
	var ok bool
	_ = h.withLock(false, func() error {
		foundRoom, found, ok = h.resolve(workspace, provider, sessionID)
		return nil
	})
	return foundRoom.clone(), found, ok
}

func (h *Hub) resolve(workspace, provider, sessionID string) (Room, Participant, bool) {
	var foundRoom Room
	var found Participant
	for _, room := range h.rooms {
		if workspace != "" && room.Workspace != workspace {
			continue
		}
		for _, p := range room.Participants {
			if (provider != "" && p.Provider != provider) || (sessionID != "" && p.SessionID != sessionID) {
				continue
			}
			if found.ID != "" {
				return Room{}, Participant{}, false
			}
			foundRoom, found = room, p
		}
	}
	return foundRoom, found, found.ID != ""
}

func (h *Hub) Status(roomID, participantID string) (Status, error) {
	var status Status
	err := h.withLock(false, func() error {
		room := h.rooms[roomID]
		index := room.participantIndex(participantID)
		if index < 0 {
			return nil
		}
		board, err := h.board(room)
		if err != nil {
			return err
		}
		p := room.Participants[index]
		unread := make(map[string]int)
		for _, peer := range room.Participants {
			if peer.ID != p.ID {
				unread[peer.ID] = 0
			}
		}
		for _, entry := range board.EntriesAfter(p.ReadCursor) {
			if entry.ParticipantID != p.ID {
				unread[entry.ParticipantID]++
			}
		}
		room = room.clone()
		status = Status{Bound: true, Room: &room, Participant: &p, Unread: unread, Handoff: "idle"}
		return nil
	})
	return status, err
}

func (h *Hub) Read(roomID, participantID string, opts ReadOptions) (ReadResult, error) {
	var res ReadResult
	err := h.withLock(false, func() error {
		room := h.rooms[roomID]
		index := room.participantIndex(participantID)
		if index < 0 {
			return nil
		}
		if opts.Limit < 0 {
			return fmt.Errorf("%w: negative limit", ErrInvalid)
		}
		if opts.MaxChars < 0 {
			return fmt.Errorf("%w: negative max_chars", ErrInvalid)
		}
		board, err := h.board(room)
		if err != nil {
			return err
		}
		latest := board.LatestSeq()
		p := room.Participants[index]
		switch opts.Mode {
		case "path":
			res = ReadResult{Bound: true, RoomID: room.ID, Path: board.Path(), LatestSeq: latest}
			return nil
		case "full", "index":
			entries := board.Entries()
			filtered := make([]blackboard.Entry, 0, len(entries))
			for _, entry := range entries {
				if opts.AfterSeq > 0 && entry.Seq <= opts.AfterSeq {
					continue
				}
				if opts.BeforeSeq > 0 && entry.Seq >= opts.BeforeSeq {
					continue
				}
				filtered = append(filtered, entry)
			}
			forward := opts.AfterSeq > 0 && opts.BeforeSeq == 0
			hasMore := false
			if opts.Limit > 0 && len(filtered) > opts.Limit {
				hasMore = true
				if forward {
					filtered = filtered[:opts.Limit]
				} else {
					filtered = filtered[len(filtered)-opts.Limit:]
				}
			}
			if opts.Mode == "full" && opts.MaxChars > 0 && len(filtered) > 1 {
				if forward {
					total := 0
					end := 0
					for i, entry := range filtered {
						n := utf8.RuneCountInString(entry.Content)
						if i > 0 && total+n > opts.MaxChars {
							hasMore = true
							break
						}
						total += n
						end = i + 1
					}
					filtered = filtered[:end]
				} else {
					total := 0
					start := len(filtered)
					for i := len(filtered) - 1; i >= 0; i-- {
						n := utf8.RuneCountInString(filtered[i].Content)
						if start < len(filtered) && total+n > opts.MaxChars {
							hasMore = true
							break
						}
						total += n
						start = i
					}
					filtered = filtered[start:]
				}
			}
			res = ReadResult{
				Bound:     true,
				RoomID:    room.ID,
				Entries:   filtered,
				Cursor:    p.ReadCursor,
				LatestSeq: latest,
				HasMore:   hasMore,
			}
			return nil
		case "", "diff":
			var diffErr error
			res, diffErr = h.diff(room, index, board.EntriesAfter(p.ReadCursor), latest, opts)
			return diffErr
		default:
			return fmt.Errorf("%w: unknown read mode %q", ErrInvalid, opts.Mode)
		}
	})
	return res, err
}

func (h *Hub) diff(room Room, index int, entries []blackboard.Entry, latest uint64, opts ReadOptions) (ReadResult, error) {
	p := room.Participants[index]
	cursor := p.ReadCursor
	diff := make([]blackboard.Entry, 0)
	hasMore := false
	totalChars := 0
	for _, entry := range entries {
		if entry.ParticipantID != p.ID {
			if opts.Limit > 0 && len(diff) == opts.Limit {
				hasMore = true
				break
			}
			n := utf8.RuneCountInString(entry.Content)
			if opts.MaxChars > 0 && len(diff) > 0 && totalChars+n > opts.MaxChars {
				hasMore = true
				break
			}
			diff = append(diff, entry)
			totalChars += n
		}
		cursor = entry.Seq
	}
	effectiveCursor := p.ReadCursor
	if !opts.Peek && cursor > p.ReadCursor {
		room = room.clone()
		room.Participants[index].ReadCursor = cursor
		if err := h.save(room); err != nil {
			return ReadResult{}, err
		}
		h.rooms[room.ID] = room
		effectiveCursor = cursor
	}
	return ReadResult{
		Bound:     true,
		RoomID:    room.ID,
		Entries:   diff,
		Cursor:    effectiveCursor,
		LatestSeq: latest,
		HasMore:   hasMore,
	}, nil
}

func (h *Hub) Blackboard(roomID string) ([]blackboard.Entry, error) {
	var entries []blackboard.Entry
	err := h.withLock(false, func() error {
		if room, ok := h.rooms[roomID]; ok && len(room.Participants) > 0 {
			board, err := h.board(room)
			if err != nil {
				return err
			}
			entries = board.Entries()
			return nil
		}
		loaded, err := blackboard.Load(h.roomsDir, roomID)
		if errors.Is(err, os.ErrNotExist) {
			return ErrRoomNotFound
		}
		entries = loaded
		return err
	})
	return entries, err
}

func (h *Hub) board(room Room) (*blackboard.Store, error) {
	jsonlPath := filepath.Join(h.roomsDir, room.ID+".jsonl")
	if board := h.boards[room.ID]; board != nil {
		info, err := os.Stat(jsonlPath)
		cached := h.boardInfo[room.ID]
		if err == nil && cached != nil && os.SameFile(cached, info) &&
			info.Size() == cached.Size() && info.ModTime().Equal(cached.ModTime()) {
			return board, nil
		}
	}
	h.migrateLegacyRoom(room)
	board, err := blackboard.Open(h.roomsDir, room.ID)
	if err != nil {
		return nil, err
	}
	h.boards[room.ID] = board
	h.refreshBoardInfo(room.ID)
	return board, nil
}

func (h *Hub) refreshBoardInfo(roomID string) {
	if info, err := os.Stat(filepath.Join(h.roomsDir, roomID+".jsonl")); err == nil {
		h.boardInfo[roomID] = info
	} else {
		delete(h.boardInfo, roomID)
	}
}

// migrateLegacyRoom copies a pre-AGENTBRIDGE_HOME workspace blackboard into
// roomsDir once when the target file does not yet exist.
func (h *Hub) migrateLegacyRoom(room Room) {
	if room.Workspace == "" || room.ID == "" {
		return
	}
	target := filepath.Join(h.roomsDir, room.ID+".jsonl")
	if _, err := os.Stat(target); err == nil {
		return
	}
	legacy := filepath.Join(room.Workspace, ".agent", "blackboard", room.ID+".jsonl")
	data, err := os.ReadFile(legacy)
	if err != nil || len(data) == 0 {
		return
	}
	if err := os.MkdirAll(h.roomsDir, 0700); err != nil {
		return
	}
	_ = os.WriteFile(target, data, 0600)
}

func (h *Hub) roomsWith(replacement Room, removeID string) []Room {
	rooms := make([]Room, 0, len(h.rooms)+1)
	for id, room := range h.rooms {
		if id != replacement.ID && id != removeID {
			rooms = append(rooms, room.clone())
		}
	}
	if replacement.ID != "" && replacement.ID != removeID {
		rooms = append(rooms, replacement.clone())
	}
	slices.SortFunc(rooms, func(a, b Room) int { return cmp.Compare(a.ID, b.ID) })
	return rooms
}

func (h *Hub) save(room Room) error {
	return h.writeState(h.roomsWith(room, ""))
}

func (h *Hub) saveWithout(roomID string) error {
	return h.writeState(h.roomsWith(Room{}, roomID))
}

func (h *Hub) writeState(rooms []Room) error {
	dir := filepath.Dir(h.state)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())

	enc := json.NewEncoder(tmp)
	enc.SetIndent("", "  ")
	err = errors.Join(enc.Encode(storedState{Rooms: rooms}), tmp.Sync(), tmp.Close())
	if err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), h.state); err != nil {
		return err
	}
	h.stateInfo, _ = os.Stat(h.state)
	return nil
}

func newID(prefix string) (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(random[:]), nil
}

func workspacePath(workspace string) (string, error) {
	path, err := filepath.Abs(workspace)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real, nil
	}
	cur := path
	var suffix []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return path, nil
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(suffix)+1)
			parts = append(parts, real)
			for i := len(suffix) - 1; i >= 0; i-- {
				parts = append(parts, suffix[i])
			}
			return filepath.Join(parts...), nil
		}
	}
}

func existingWorkspace(workspace string) (string, error) {
	if strings.TrimSpace(workspace) == "" {
		return "", fmt.Errorf("%w: workspace is required", ErrInvalid)
	}
	path, err := workspacePath(workspace)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: workspace must be a directory", ErrInvalid)
	}
	return path, nil
}
