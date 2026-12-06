package server

import (
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os/exec"
)

// NewFileID generates an RFC 4122 v4 UUID used as the stable track primary key.
func NewFileID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[:8], h[8:12], h[12:16], h[16:20], h[20:]), nil
}

// StableFileID returns the existing ID, or creates one on first scan.
func StableFileID(existing string) (string, error) {
	if existing != "" {
		return existing, nil
	}
	return NewFileID()
}

// ComputeMD5 hashes whole-file bytes; it is only a change precheck, never an identity.
func ComputeMD5(r io.Reader) (string, error) {
	h := md5.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ComputeAudioHash hashes decoded PCM frames. Tag bytes are never part of the input,
// so writing MC_FILE_ID to Genre does not change the hash.
func ComputeAudioHash(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ComputeAudioHashFromFile decodes the file to 16 kHz mono PCM and hashes only
// those frames. Tag bytes are excluded, so tag write-back does not change it.
func ComputeAudioHashFromFile(ffmpeg, path string) (string, error) {
	if ffmpeg == "" {
		return "", fmt.Errorf("ffmpeg 路径为空")
	}
	cmd := exec.Command(ffmpeg, "-v", "error", "-i", path, "-f", "s16le", "-ac", "1", "-ar", "16000", "pipe:1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(h, out); err != nil {
		_ = cmd.Process.Kill()
		return "", err
	}
	if err := cmd.Wait(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
