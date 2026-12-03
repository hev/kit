package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// ThreadSnapshot contains a thread and its ordered posts, including its opener.
type ThreadSnapshot struct {
	Thread Thread `json:"thread"`
	Posts  []Post `json:"posts"`
}

// WalkFiles reads both file layouts without initializing or upgrading the source.
// An old thread file stays authoritative until a running upgrade replaces it.
func WalkFiles(dir string, visit func(ThreadSnapshot) error) error {
	info, err := os.Stat(filepath.Join(dir, "threads"))
	if err != nil || !info.IsDir() {
		return fmt.Errorf("board source needs a threads directory")
	}
	f := &fileStore{dir: dir}
	ids, err := f.ids()
	if err != nil {
		return err
	}
	for _, id := range ids {
		var legacy legacyThread
		raw, err := os.ReadFile(f.threadPath(id))
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &legacy); err != nil {
			return err
		}
		legacy.ID, legacy.N = id, 1
		t := &fileThread{filePost: legacy.filePost, fileFlags: legacy.fileFlags}
		if legacy.Replies != nil {
			t.Replies = *legacy.Replies
		} else {
			t.fileFlags, err = f.readFlags(id)
			if err != nil {
				return err
			}
			ns, err := numbered(f.replyDir(id))
			if err != nil {
				return err
			}
			for _, n := range ns {
				if strconv.IntSize == 32 && n > 1<<31-1 {
					return fmt.Errorf("post number exceeds platform limit")
				}
				p, err := readPost(f.replyPath(id, int(n)))
				if err != nil {
					return err
				}
				t.Replies = append(t.Replies, *p)
			}
		}
		posts := []Post{t.opener()}
		for _, p := range t.Replies {
			posts = append(posts, t.reply(p))
		}
		if err := visit(ThreadSnapshot{Thread: t.thread(), Posts: posts}); err != nil {
			return err
		}
	}
	return nil
}
