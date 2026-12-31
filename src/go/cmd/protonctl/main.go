// protonctl is a second Proton Drive client for manual tests, e.g. the remote checklist in doc/development/testing.md: it changes the drive as the web app would, through a saved session.
//
//	protonctl SESSION ls PATH            the items in a folder
//	protonctl SESSION tree PATH          every path below a folder
//	protonctl SESSION put LOCAL PATH     upload a file (a new revision if it exists)
//	protonctl SESSION mkdir PATH         create a folder
//	protonctl SESSION trash PATH         move an item to the trash
//	protonctl SESSION mv PATH NEWPATH    rename or move an item (NEWPATH's folder must exist)
//	protonctl SESSION restore PATH       restore an item from the trash, back to PATH
//	protonctl SESSION shared             the folders other accounts share with this one: share ID, name, owner
//	protonctl SESSION in SHAREID ls /    any of the commands above in such a folder; PATH starts at the folder
//
// PATH starts at the drive's root ("/Photos/a.txt"). SESSION is a JSON file with the session (uid, access_token, refresh_token, salted_key_pass), the value `session` of the remote's section in Syncative's rclone config. Renewed tokens are written back to that file. Don't use a session while Syncative uses it: a renewal by one signs the other out.
package main

import (
	"context"
	"fmt"
	"os"
	"path"
	"strings"

	"syncative/go/proton/drive"
)

func main() {
	if len(os.Args) < 3 {
		fail(fmt.Errorf("usage: protonctl SESSION ls|tree|put|mkdir|trash|mv|restore|shared|in ARGS"))
	}
	sessionPath, cmd, args := os.Args[1], os.Args[2], os.Args[3:]
	ctx := context.Background()
	s, err := drive.ResumeFile(ctx, sessionPath)
	if err != nil {
		fail(err)
	}
	err = run(ctx, s, cmd, args)
	s.Close()
	if err != nil {
		fail(err)
	}
}

func run(ctx context.Context, s *drive.Session, cmd string, args []string) error {
	switch {
	case cmd == "ls" && len(args) == 1:
		id, err := linkID(ctx, s, args[0])
		if err != nil {
			return err
		}
		entries, err := s.ListDirectory(ctx, id)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.IsDir {
				fmt.Println(e.Name + "/")
			} else {
				fmt.Println(e.Name)
			}
		}
		return nil
	case cmd == "tree" && len(args) == 1:
		id, err := linkID(ctx, s, args[0])
		if err != nil {
			return err
		}
		return tree(ctx, s, id, "")
	case cmd == "put" && len(args) == 2:
		parent, err := linkID(ctx, s, path.Dir(args[1]))
		if err != nil {
			return err
		}
		_, err = s.UploadFile(ctx, parent, path.Base(args[1]), args[0])
		return err
	case cmd == "mkdir" && len(args) == 1:
		parent, err := linkID(ctx, s, path.Dir(args[0]))
		if err != nil {
			return err
		}
		_, err = s.CreateFolder(ctx, parent, path.Base(args[0]))
		return err
	case cmd == "trash" && len(args) == 1:
		id, err := linkID(ctx, s, args[0])
		if err != nil {
			return err
		}
		return s.TrashLink(ctx, id)
	case cmd == "mv" && len(args) == 2:
		id, err := linkID(ctx, s, args[0])
		if err != nil {
			return err
		}
		parent, err := linkID(ctx, s, path.Dir(args[1]))
		if err != nil {
			return err
		}
		return s.Move(ctx, id, parent, path.Base(args[1]))
	case cmd == "restore" && len(args) == 1:
		parent, err := linkID(ctx, s, path.Dir(args[0]))
		if err != nil {
			return err
		}
		trashed, err := s.TrashedChildren(ctx, parent)
		if err != nil {
			return err
		}
		for _, item := range trashed {
			if item.Name == path.Base(args[0]) {
				return s.Restore(ctx, item.Link.LinkID)
			}
		}
		return fmt.Errorf("%s: not in the trash", args[0])
	case cmd == "shared" && len(args) == 0:
		folders, err := s.SharedFolders(ctx)
		if err != nil {
			return err
		}
		for _, f := range folders {
			if f.Problem != nil {
				fmt.Printf("%s\t%v\n", f.ShareID, f.Problem)
			} else {
				fmt.Printf("%s\t%s\t%s\n", f.ShareID, f.Name, f.Owner)
			}
		}
		return nil
	case cmd == "in" && len(args) >= 2:
		view, err := s.View(ctx, args[0])
		if err != nil {
			return err
		}
		return run(ctx, view, args[1], args[2:])
	}
	return fmt.Errorf("unknown command or wrong arguments: %s %v", cmd, args)
}

// linkID finds the item at `p` by walking from the root.
func linkID(ctx context.Context, s *drive.Session, p string) (string, error) {
	id := s.RootLinkID()
	for _, name := range strings.Split(strings.Trim(p, "/"), "/") {
		if name == "" {
			continue
		}
		entries, err := s.ListDirectory(ctx, id)
		if err != nil {
			return "", err
		}
		next := ""
		for _, e := range entries {
			if e.Name == name {
				next = e.LinkID
				break
			}
		}
		if next == "" {
			return "", fmt.Errorf("%s: not found", p)
		}
		id = next
	}
	return id, nil
}

// tree prints every path below the folder `id`, each prefixed with `prefix`.
func tree(ctx context.Context, s *drive.Session, id, prefix string) error {
	entries, err := s.ListDirectory(ctx, id)
	if err != nil {
		return err
	}
	for _, e := range entries {
		fmt.Println(prefix + e.Name)
		if e.IsDir {
			if err := tree(ctx, s, e.LinkID, prefix+e.Name+"/"); err != nil {
				return err
			}
		}
	}
	return nil
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "protonctl:", err)
	os.Exit(1)
}
