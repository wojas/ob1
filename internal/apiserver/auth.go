package apiserver

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type AuthState struct {
	Token     string    `json:"token"`
	CreatedAt time.Time `json:"created_at"`
}

func LoadOrCreateAuth(root string) (AuthState, error) {
	configDir := filepath.Join(root, configDirName)
	authPath := filepath.Join(configDir, authFileName)

	body, err := os.ReadFile(authPath)
	if err == nil {
		var state AuthState
		if err := json.Unmarshal(body, &state); err != nil {
			return AuthState{}, fmt.Errorf("decode %s: %w", authPath, err)
		}
		if strings.TrimSpace(state.Token) == "" {
			return AuthState{}, fmt.Errorf("%s does not contain a token", authPath)
		}
		return state, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return AuthState{}, err
	}

	if err := os.MkdirAll(configDir, dirPerm); err != nil {
		return AuthState{}, fmt.Errorf("create api auth directory: %w", err)
	}

	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return AuthState{}, fmt.Errorf("generate api token: %w", err)
	}
	state := AuthState{
		Token:     hex.EncodeToString(tokenBytes),
		CreatedAt: time.Now().UTC(),
	}
	encoded, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return AuthState{}, fmt.Errorf("encode api auth: %w", err)
	}
	encoded = append(encoded, '\n')

	tempFile, err := os.CreateTemp(configDir, authFileName+".*.tmp")
	if err != nil {
		return AuthState{}, fmt.Errorf("create api auth temp file: %w", err)
	}
	tempPath := tempFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tempPath)
		}
	}()
	if err := tempFile.Chmod(filePerm); err != nil {
		_ = tempFile.Close()
		return AuthState{}, fmt.Errorf("chmod api auth temp file: %w", err)
	}
	if _, err := tempFile.Write(encoded); err != nil {
		_ = tempFile.Close()
		return AuthState{}, fmt.Errorf("write api auth temp file: %w", err)
	}
	if err := tempFile.Sync(); err != nil {
		_ = tempFile.Close()
		return AuthState{}, fmt.Errorf("sync api auth temp file: %w", err)
	}
	if err := tempFile.Close(); err != nil {
		return AuthState{}, fmt.Errorf("close api auth temp file: %w", err)
	}
	if err := os.Rename(tempPath, authPath); err != nil {
		return AuthState{}, fmt.Errorf("replace api auth file: %w", err)
	}
	cleanup = false

	return state, nil
}
