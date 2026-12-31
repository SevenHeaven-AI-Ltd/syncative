package rclonefs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"syncative/go/proton/drive"
	"syncative/go/rclone"
	"syncative/go/rclone/changes"

	api "github.com/ProtonMail/go-proton-api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/cache"
	"github.com/rclone/rclone/fs/object"
)

const (
	me    = "me@example.com"
	alice = "alice@example.com"
	bob   = "bob@example.com"
)

func write(t *testing.T, f *Fs, remote, content string) fs.Object {
	t.Helper()
	o, err := tryWrite(f, remote, content)
	if err != nil {
		t.Fatalf("writing %s: %v", remote, err)
	}
	return o
}

func tryWrite(f *Fs, remote, content string) (fs.Object, error) {
	return f.Put(context.Background(), strings.NewReader(content), object.NewStaticObjectInfo(remote, time.Now(), int64(len(content)), true, nil, nil))
}

func read(t *testing.T, f *Fs, remote string) string {
	t.Helper()
	o, err := f.NewObject(context.Background(), remote)
	if err != nil {
		t.Fatalf("finding %s: %v", remote, err)
	}
	r, err := o.Open(context.Background())
	if err != nil {
		t.Fatalf("opening %s: %v", remote, err)
	}
	defer r.Close()
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatalf("reading %s: %v", remote, err)
	}
	return buf.String()
}

func names(t *testing.T, f *Fs, dir string) string {
	t.Helper()
	entries, err := f.List(context.Background(), dir)
	if err != nil {
		t.Fatalf("listing %q: %v", dir, err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, strings.TrimPrefix(e.Remote(), dir+"/"))
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

// project is a folder of alice with a file, shared with me; `mine` and `hers` are the two backends.
func project(t *testing.T, permissions int) (f *fakeDrive, mine, hers *Fs, folder, share string) {
	t.Helper()
	f = newFakeDrive(t, me, alice, bob)
	above := f.folder(alice, "", "Work")
	folder = f.folder(alice, above, "Project")
	hers = f.signedIn("A", alice, "")
	write(t, hers, "Work/Project/plan.txt", "the plan")
	write(t, hers, "Work/private.txt", "not shared")
	share = f.share(alice, folder, me, permissions)
	return f, f.signedIn("P", me, ""), hers, folder, share
}

const inProject = SharedWithMe + "/Project (" + alice + ")"

func TestSharedFolderIsReadAndWritten(t *testing.T) {
	f, mine, hers, _, _ := project(t, editor)
	ctx := context.Background()
	if err := mine.Mkdir(ctx, "Own"); err != nil {
		t.Fatal(err)
	}
	if got := names(t, mine, ""); got != "Own" {
		t.Errorf("the drive's root lists %q", got)
	}
	if got := names(t, mine, SharedWithMe); got != "Project ("+alice+")" {
		t.Errorf("shared with me: %q", got)
	}
	if got := names(t, mine, inProject); got != "plan.txt" {
		t.Errorf("the shared folder lists %q", got)
	}
	if got := read(t, mine, inProject+"/plan.txt"); got != "the plan" {
		t.Errorf("read %q", got)
	}

	// What I write is signed by me, and the owner reads it.
	write(t, mine, inProject+"/Notes/mine.txt", "my notes")
	hers.DirCacheFlush()
	if got := read(t, hers, "Work/Project/Notes/mine.txt"); got != "my notes" {
		t.Errorf("the owner reads %q", got)
	}
	write(t, mine, inProject+"/plan.txt", "a better plan")
	hers.DirCacheFlush()
	if got := read(t, hers, "Work/Project/plan.txt"); got != "a better plan" {
		t.Errorf("the owner reads %q after my change", got)
	}
	for _, link := range f.links {
		if link.Type == api.LinkTypeFile && len(link.revisions) == 2 && link.revisions[0].State != api.RevisionStateObsolete {
			t.Error("the owner's version is gone")
		}
	}

	// Rename, move and delete within the folder.
	o, err := mine.NewObject(ctx, inProject+"/plan.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mine.Move(ctx, o, inProject+"/Notes/final.txt"); err != nil {
		t.Fatal(err)
	}
	if err := mine.DirMove(ctx, mine, inProject+"/Notes", inProject+"/Texts"); err != nil {
		t.Fatal(err)
	}
	hers.DirCacheFlush()
	if got := names(t, hers, "Work/Project/Texts"); got != "final.txt, mine.txt" {
		t.Errorf("the owner lists %q after my moves", got)
	}
	if o, err = mine.NewObject(ctx, inProject+"/Texts/final.txt"); err != nil {
		t.Fatal(err)
	}
	if err := o.Remove(ctx); err != nil {
		t.Fatal(err)
	}
	if got := names(t, mine, inProject+"/Texts"); got != "mine.txt" {
		t.Errorf("after deleting: %q", got)
	}
}

// The owner's older versions survive my upload, unlike in my own drive.
func TestOwnersVersionsStay(t *testing.T) {
	f, mine, _, _, _ := project(t, editor)
	write(t, mine, inProject+"/plan.txt", "mine")
	write(t, mine, "own.txt", "one")
	write(t, mine, "own.txt", "two")
	f.mu.Lock()
	defer f.mu.Unlock()
	counts := map[string]int{}
	for _, link := range f.links {
		if len(link.revisions) > 1 {
			counts[link.volume]++
		}
	}
	if counts[f.accounts[alice].volume] != 1 || counts[f.accounts[me].volume] != 0 {
		t.Errorf("files with older versions: %v", counts)
	}
}

func TestBackendRootedInASharedFolder(t *testing.T) {
	f, _, _, _, _ := project(t, editor)
	rooted := f.backend("P", inProject)
	if got := names(t, rooted, ""); got != "plan.txt" {
		t.Errorf("lists %q", got)
	}
	write(t, rooted, "new.txt", "new")
	if got := read(t, rooted, "new.txt"); got != "new" {
		t.Errorf("read %q", got)
	}
	token, err := rooted.ChangesStartToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	write(t, f.backend("A", ""), "Work/Project/hers.txt", "hers")
	var seen []string
	if _, err := rooted.ChangesSince(context.Background(), func(path string, _ fs.EntryType) { seen = append(seen, path) }, token); err != nil {
		t.Fatal(err)
	}
	if len(seen) == 0 || seen[0] != "hers.txt" {
		t.Errorf("a mount hears of %q", seen)
	}
}

func TestSharedFoldersOfTheSameNameStayApart(t *testing.T) {
	f, mine, _, _, first := project(t, viewer)
	other := f.folder(bob, "", "Project")
	f.share(bob, other, me, viewer)
	if got := names(t, mine, SharedWithMe); got != "Project ("+alice+"), Project ("+bob+")" {
		t.Errorf("two owners: %q", got)
	}
	if got := names(t, mine, SharedWithMe+"/Project ("+bob+")"); got != "" {
		t.Errorf("bob's folder lists %q", got)
	}

	second := f.share(alice, f.folder(alice, "", "Project"), me, viewer)
	mine.DirCacheFlush()
	exact := func(share string) string { return "Project (" + alice + ") [" + share[:shortIDLen] + "]" }
	want := []string{exact(first), exact(second), "Project (" + bob + ")"}
	sort.Strings(want)
	if got := names(t, mine, SharedWithMe); got != strings.Join(want, ", ") {
		t.Errorf("the same owner twice: %q", got)
	}
	if got := names(t, mine, SharedWithMe+"/"+exact(first)); got != "plan.txt" {
		t.Errorf("the first lists %q", got)
	}
	// The name that fits both leads to neither.
	if _, err := mine.List(context.Background(), inProject); err == nil || errors.Is(err, fs.ErrorDirNotFound) {
		t.Errorf("an ambiguous name: %v", err)
	}
	// Alone again, both names lead to it.
	f.withdraw(second)
	mine.DirCacheFlush()
	for _, dir := range []string{inProject, SharedWithMe + "/" + exact(first)} {
		if got := names(t, mine, dir); got != "plan.txt" {
			t.Errorf("%s lists %q", dir, got)
		}
	}
}

// An empty listing would read as every file deleted.
func TestLostSharedFolderIsNeverEmpty(t *testing.T) {
	ctx := context.Background()
	missing := func(t *testing.T, mine *Fs, dir string) {
		t.Helper()
		for _, state := range []string{"known", "looked up again"} {
			entries, err := mine.List(ctx, dir)
			if !errors.Is(err, fs.ErrorDirNotFound) {
				t.Errorf("%s, %s: %d entries, %v", dir, state, len(entries), err)
			}
			mine.DirCacheFlush()
		}
	}
	for name, lose := range map[string]func(f *fakeDrive, folder, share string){
		"withdrawn":            func(f *fakeDrive, _, share string) { f.withdraw(share) },
		"trashed by the owner": func(f *fakeDrive, folder, _ string) { f.setState(folder, api.LinkStateTrashed) },
	} {
		t.Run(name, func(t *testing.T) {
			f, mine, _, folder, share := project(t, editor)
			if got := names(t, mine, inProject); got != "plan.txt" {
				t.Fatalf("lists %q", got)
			}
			lose(f, folder, share)
			missing(t, mine, inProject)
			if got := names(t, mine, SharedWithMe); got != "" {
				t.Errorf("still offered: %q", got)
			}
			// Nor can it be created again.
			if err := mine.Mkdir(ctx, inProject); err == nil {
				t.Error("mkdir made a folder where the shared one was")
			}
			if _, err := tryWrite(mine, inProject+"/a.txt", "a"); err == nil {
				t.Error("a file was written where the shared folder was")
			}
		})
	}
	// Anything else that goes wrong is an error of its own: the folder may well be there.
	for name, by := range map[string]refusal{"server error": down, "captcha": captcha} {
		for _, path := range []string{"/sharedwithme", "/children", "/links/"} {
			t.Run(name+" at "+path, func(t *testing.T) {
				f, mine, _, _, _ := project(t, editor)
				f.breakRequests(by, path)
				entries, err := mine.List(ctx, inProject)
				if err == nil || errors.Is(err, fs.ErrorDirNotFound) {
					t.Errorf("%d entries, %v", len(entries), err)
				}
			})
		}
	}
}

// An upload cut off by a lost network leaves a draft, which doesn't say whose it is.
func TestOnlyOwnDraftsGiveWay(t *testing.T) {
	f, mine, _, _, _ := project(t, editor)
	for _, name := range []string{"plan.txt", "new.txt"} {
		f.breakRequests(down, "POST /block/", "DELETE ")
		if _, err := tryWrite(mine, inProject+"/"+name, "cut off"); err == nil {
			t.Fatalf("%s: written without its blocks", name)
		}
		f.breakRequests(down)
		write(t, mine, inProject+"/"+name, "second try")
		if got := read(t, mine, inProject+"/"+name); got != "second try" {
			t.Errorf("%s: read %q", name, got)
		}
	}

	// Somebody else's stays, until it is old.
	f.mu.Lock()
	var theirs *fakeRevision
	for _, link := range f.links {
		if link.Type == api.LinkTypeFile && link.State == api.LinkStateActive && f.contextShare(me, link.LinkID) != nil && theirs == nil {
			theirs = f.newRevision(link)
		}
	}
	f.mu.Unlock()
	refused := 0
	for _, name := range []string{"plan.txt", "new.txt"} {
		if _, err := tryWrite(mine, inProject+"/"+name, "third try"); errors.Is(err, drive.ErrUploadInProgress) {
			refused++
		} else if err != nil {
			t.Error(err)
		}
	}
	if refused != 1 {
		t.Errorf("%d files wait for somebody else's upload", refused)
	}
	f.mu.Lock()
	theirs.CreateTime -= 24 * 60 * 60
	f.mu.Unlock()
	for _, name := range []string{"plan.txt", "new.txt"} {
		write(t, mine, inProject+"/"+name, "fourth try")
	}
}

func TestViewOnlyFolderTakesNoChanges(t *testing.T) {
	f, mine, _, _, _ := project(t, viewer)
	ctx := context.Background()
	if got := read(t, mine, inProject+"/plan.txt"); got != "the plan" {
		t.Errorf("read %q", got)
	}
	o, err := mine.NewObject(ctx, inProject+"/plan.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, create := tryWrite(mine, inProject+"/new.txt", "new")
	_, change := tryWrite(mine, inProject+"/plan.txt", "changed")
	_, move := mine.Move(ctx, o, inProject+"/moved.txt")
	for what, err := range map[string]error{
		"create": create, "change": change, "move": move, "delete": o.Remove(ctx), "mkdir": mine.Mkdir(ctx, inProject+"/New"),
	} {
		if !errors.Is(err, drive.ErrViewOnly) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if err := mine.Mkdir(ctx, inProject); err != nil {
		t.Errorf("mkdir of the folder itself: %v", err)
	}
	if n := f.changesBy(me); n != 0 {
		t.Errorf("%d requests to change something", n)
	}
}

func checkSharesAlways(t *testing.T) {
	before := drive.ShareCheckInterval
	drive.ShareCheckInterval = 0
	t.Cleanup(func() { drive.ShareCheckInterval = before })
}

func TestRightsFollowTheOwner(t *testing.T) {
	checkSharesAlways(t)
	f, mine, _, _, share := project(t, viewer)
	for _, permissions := range []int{viewer, editor, viewer} {
		f.mu.Lock()
		f.shares[share].Memberships[0].Permissions = permissions
		f.mu.Unlock()
		if _, err := tryWrite(mine, inProject+"/mine.txt", strings.Repeat("x", permissions)); (err == nil) != (permissions == editor) {
			t.Errorf("permissions %d: %v", permissions, err)
		}
	}
}

func TestSharedLevelTakesNothing(t *testing.T) {
	_, mine, _, _, _ := project(t, editor)
	ctx := context.Background()
	own := write(t, mine, "own.txt", "own")
	if err := mine.Mkdir(ctx, "Own"); err != nil {
		t.Fatal(err)
	}
	shared, err := mine.NewObject(ctx, inProject+"/plan.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, file := tryWrite(mine, SharedWithMe+"/a.txt", "a")
	for what, err := range map[string]error{
		"mkdir": mine.Mkdir(ctx, SharedWithMe), "mkdir inside": mine.Mkdir(ctx, SharedWithMe+"/New"), "a file": file,
		"rmdir": mine.Rmdir(ctx, SharedWithMe), "purge": mine.Purge(ctx, SharedWithMe),
	} {
		if !errors.Is(err, errSharedLevel) {
			t.Errorf("%s: %v", what, err)
		}
	}
	for what, err := range map[string]error{
		"purge a shared folder": mine.Purge(ctx, inProject), "move it": mine.DirMove(ctx, mine, inProject, "Mine"), "rename it": mine.DirMove(ctx, mine, inProject, inProject+"2"),
	} {
		if !errors.Is(err, errSharedRoot) {
			t.Errorf("%s: %v", what, err)
		}
	}
	// Between two drives rclone copies.
	if _, err := mine.Move(ctx, own, inProject+"/own.txt"); err != fs.ErrorCantMove {
		t.Errorf("a file into a shared folder: %v", err)
	}
	if _, err := mine.Move(ctx, shared, "plan.txt"); err != fs.ErrorCantMove {
		t.Errorf("a file out of a shared folder: %v", err)
	}
	if err := mine.DirMove(ctx, mine, "Own", inProject+"/Own"); err != fs.ErrorCantDirMove {
		t.Errorf("a folder into a shared folder: %v", err)
	}
	if got := names(t, mine, inProject); got != "plan.txt" {
		t.Errorf("the shared folder lists %q", got)
	}
}

func TestOwnFolderOfTheNameGoesFirst(t *testing.T) {
	f, _, _, _, _ := project(t, editor)
	f.folder(me, f.folder(me, "", SharedWithMe), "Mine")
	mine := f.backend("P", "")
	if got := names(t, mine, ""); got != SharedWithMe {
		t.Errorf("the root lists %q", got)
	}
	if got := names(t, mine, SharedWithMe); got != "Mine" {
		t.Errorf("my own folder lists %q", got)
	}
}

// Each shared folder follows its owner's log, with a cursor of its own.
func TestChangesOfSharedFolders(t *testing.T) {
	defer func(d time.Duration) { rclone.AnswerReuse = d }(rclone.AnswerReuse)
	rclone.AnswerReuse = 0
	f, mine, hers, folder, share := project(t, editor)
	second := f.folder(alice, "", "Second")
	f.share(alice, second, me, viewer)
	inSecond := SharedWithMe + "/Second (" + alice + ")"
	cache.Put("P:", mine)
	defer cache.ClearConfig("P")
	ctx := context.Background()

	cursors := map[string]string{}
	pass := func(dir string) changes.Changes {
		t.Helper()
		got, err := changes.ChangesSince(ctx, "P", dir, cursors[dir])
		if err != nil {
			t.Fatalf("%q: %v", dir, err)
		}
		cursors[dir] = got.Cursor
		return got
	}
	for _, dir := range []string{"", inProject, inSecond} {
		if got := pass(dir); got.Known || got.Cursor == "" {
			t.Fatalf("first pass of %q: %+v", dir, got)
		}
	}
	if got := pass(inProject); !got.Known || len(got.Items) != 0 || got.RootID != folder {
		t.Fatalf("a quiet pass: %+v", got)
	}

	write(t, hers, "Work/Project/news.txt", "news")
	write(t, hers, "Work/hidden.txt", "hidden")
	write(t, hers, "Second/other.txt", "other")
	here := func(got changes.Changes, root string) (found []string) {
		for _, item := range got.Items {
			if !item.Gone && item.ParentID == root {
				found = append(found, item.Name)
			}
		}
		return found
	}
	got := pass(inProject)
	if names := here(got, folder); !got.Known || strings.Join(names, ", ") != "news.txt" {
		t.Errorf("the owner's new file: %+v", got)
	}
	for _, item := range got.Items {
		if !item.Gone && item.ParentID != folder {
			t.Errorf("an item of another folder: %+v", item)
		}
	}
	if got := pass(inSecond); !got.Known || strings.Join(here(got, second), ", ") != "other.txt" {
		t.Errorf("the second folder: %+v", got)
	}
	if got := pass(""); !got.Known || len(got.Items) != 0 {
		t.Errorf("my own drive hears of %+v", got)
	}

	// Moved out of the folder is gone from it.
	o, err := hers.NewObject(ctx, "Work/Project/news.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{"Second/news.txt", "Work/news.txt"} {
		write(t, hers, "Work/Project/news2.txt", "more")
		pass(inProject)
		if o, err = hers.Move(ctx, o, to); err != nil {
			t.Fatal(err)
		}
		if got := pass(inProject); !got.Known || len(got.Items) != 1 || !got.Items[0].Gone {
			t.Errorf("moved to %s: %+v", to, got)
		}
		if o, err = hers.Move(ctx, o, "Work/Project/news.txt"); err != nil {
			t.Fatal(err)
		}
		pass(inProject)
	}

	// A CAPTCHA while the log is read says nothing about where an item is.
	write(t, hers, "Second/news.txt", "elsewhere")
	mine.DirCacheFlush()
	f.breakRequests(captcha, "/links/")
	if got, err := changes.ChangesSince(ctx, "P", inProject, cursors[inProject]); err == nil && got.Known {
		for _, item := range got.Items {
			if item.Gone {
				t.Errorf("gone because of a CAPTCHA: %+v", item)
			}
		}
	}
	f.breakRequests(down)

	// Renamed by the owner: the old name leads nowhere, the new one to the same folder.
	if err := hers.DirMove(ctx, hers, "Work/Project", "Work/Plans"); err != nil {
		t.Fatal(err)
	}
	pass(inProject)
	if entries, err := mine.List(ctx, inProject); !errors.Is(err, fs.ErrorDirNotFound) {
		t.Errorf("renamed: %d entries, %v", len(entries), err)
	}
	if err := hers.DirMove(ctx, hers, "Work/Plans", "Work/Project"); err != nil {
		t.Fatal(err)
	}
	pass(inSecond)
	mine.DirCacheFlush()
	if got := names(t, mine, inProject); !strings.Contains(got, "plan.txt") {
		t.Errorf("renamed back, it lists %q", got)
	}
	pass(inProject)
	if got := pass(inProject); !got.Known {
		t.Fatalf("renamed back: %+v", got)
	}

	// Withdrawn while the owner still shares another folder: their log stays readable and says nothing. The sync gets an error, lists the folder and finds it missing.
	checkSharesAlways(t)
	f.withdraw(share)
	if got, err := changes.ChangesSince(ctx, "P", inProject, cursors[inProject]); err == nil {
		t.Errorf("withdrawn, still known: %+v", got)
	}
	if entries, err := mine.List(ctx, inProject); !errors.Is(err, fs.ErrorDirNotFound) {
		t.Errorf("withdrawn: %d entries, %v", len(entries), err)
	}
	mine.DirCacheFlush()
	if got, err := changes.ChangesSince(ctx, "P", inProject, cursors[inProject]); err != nil || got.Known || got.Cursor != "" {
		t.Errorf("withdrawn: %+v, %v", got, err)
	}
	if got := pass(inSecond); !got.Known {
		t.Errorf("the other folder after that: %+v", got)
	}
}
