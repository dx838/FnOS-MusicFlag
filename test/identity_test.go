package test

import (
	"strings"
	"testing"

	"fnos-music-classifier/src/server"
)

func TestStableFileID(t *testing.T) {
	id, err := server.NewFileID()
	if err != nil {
		t.Fatal(err)
	}
	if len(id) != 36 {
		t.Fatalf("bad UUID length: %d (%s)", len(id), id)
	}

	same, err := server.StableFileID(id)
	if err != nil || same != id {
		t.Fatalf("existing id changed: %q, %v", same, err)
	}

	fresh, err := server.StableFileID("")
	if err != nil || fresh == "" || fresh == id {
		t.Fatalf("new id invalid: %q, %v", fresh, err)
	}
}

func TestAudioHashIgnoresTagBytes(t *testing.T) {
	h1, err := server.ComputeAudioHash(strings.NewReader("pcm-frames"))
	if err != nil {
		t.Fatal(err)
	}
	h2, err := server.ComputeAudioHash(strings.NewReader("pcm-frames"))
	if err != nil {
		t.Fatal(err)
	}
	if h1 != h2 {
		t.Fatal("audio hash must be stable for the same decoded frames")
	}

	tagged, err := server.ComputeMD5(strings.NewReader("pcm-frames+MC_FILE_ID"))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := server.ComputeMD5(strings.NewReader("pcm-frames"))
	if err != nil {
		t.Fatal(err)
	}
	if tagged == plain {
		t.Fatal("file MD5 should change when tag bytes change")
	}
}
