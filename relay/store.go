package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"github.com/surgepointprod/srt-relay/internal/control"
)

// Store persists stream definitions and desired edge configs as JSON.
type Store struct {
	mu   sync.Mutex
	path string
	st   storeState
}

type storeState struct {
	Streams       []StreamDef                     `json:"streams"`
	Edges         map[string]control.EdgeConfig   `json:"edge_configs"`
	RemoteConfigs map[string]control.RemoteConfig `json:"edge_remote_configs,omitempty"`
}

// OpenStore loads (or initialises) dir/state.json.
func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{
		path: filepath.Join(dir, "state.json"),
		st: storeState{
			Edges:         map[string]control.EdgeConfig{},
			RemoteConfigs: map[string]control.RemoteConfig{},
		},
	}
	b, err := os.ReadFile(s.path)
	if err == nil {
		if err := json.Unmarshal(b, &s.st); err != nil {
			return nil, err
		}
		if s.st.Edges == nil {
			s.st.Edges = map[string]control.EdgeConfig{}
		}
		if s.st.RemoteConfigs == nil {
			s.st.RemoteConfigs = map[string]control.RemoteConfig{}
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return s, nil
}

func (s *Store) saveLocked() error {
	b, err := json.MarshalIndent(s.st, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// Streams returns persisted stream definitions.
func (s *Store) Streams() []StreamDef {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]StreamDef(nil), s.st.Streams...)
}

// SaveStreams replaces the stream list.
func (s *Store) SaveStreams(d []StreamDef) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st.Streams = d
	return s.saveLocked()
}

// EdgeConfig returns the legacy desired config for an edge.
func (s *Store) EdgeConfig(id string) (control.EdgeConfig, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.st.Edges[id]
	return c, ok
}

// SaveEdgeConfig stores the legacy desired config for an edge.
func (s *Store) SaveEdgeConfig(id string, c control.EdgeConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st.Edges[id] = c
	return s.saveLocked()
}

// EdgeRemoteConfig returns the desired full remote config for an edge.
func (s *Store) EdgeRemoteConfig(id string) (control.RemoteConfig, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.st.RemoteConfigs[id]
	return c, ok
}

// SaveEdgeRemoteConfig stores the desired full remote config for an edge.
func (s *Store) SaveEdgeRemoteConfig(id string, c control.RemoteConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.st.RemoteConfigs == nil {
		s.st.RemoteConfigs = map[string]control.RemoteConfig{}
	}
	s.st.RemoteConfigs[id] = c
	return s.saveLocked()
}
