package rclonefs

// Folders that other accounts share with this one, below the folder "Shared with me" at the drive's top: "Shared with me/<name> (<owner's address>)/…".
//
// "Shared with me" exists only as a path. The listing of the drive's root leaves it out, or a sync folder of the whole drive would download everything anybody shares and take a withdrawn folder for a deleted one. The directory cache knows a folder in a share as "<share ID>|<link ID>", so each call finds the drive (drive.Session.View) its folder is in; everything given to the sync is the plain link ID.

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
	"time"

	"syncative/go/proton/drive"
	"syncative/go/rclone/changes"

	"github.com/rclone/rclone/fs"
)

// SharedWithMe is the name of the folder holding the shared ones; src/domain/remote.rs has the same.
const SharedWithMe = "Shared with me"

const (
	// sharedWithMeID stands for that folder in the directory cache.
	sharedWithMeID = "shared-with-me"
	// shareSeparator is in no Proton ID, which are base64.
	shareSeparator = "|"
	// shortIDLen is how much of a share's ID tells folders of the same name and owner apart.
	shortIDLen = 8
)

var (
	errSharedLevel = errors.New(`only folders others share with you can be in "` + SharedWithMe + `"; choose one of them`)
	errSharedRoot  = errors.New("this folder belongs to somebody else: leave it in Proton Drive instead of moving or deleting it")
)

// folderID is the directory cache's ID of folder `linkID` in `share`, "" for the account's own drive.
func folderID(share, linkID string) string {
	if share == "" || linkID == "" {
		return linkID
	}
	return share + shareSeparator + linkID
}

// splitFolderID undoes folderID.
func splitFolderID(id string) (share, linkID string) {
	if share, linkID, ok := strings.Cut(id, shareSeparator); ok {
		return share, linkID
	}
	return "", id
}

// location is a folder and the drive it is in.
type location struct {
	sess   *drive.Session
	share  string
	linkID string
}

// locate finds the drive of the directory cache's folder `id`.
func (f *Fs) locate(ctx context.Context, id string) (location, error) {
	if id == sharedWithMeID {
		return location{}, errSharedLevel
	}
	share, linkID := splitFolderID(id)
	sess, err := f.driveOf(ctx, share)
	return location{sess: sess, share: share, linkID: linkID}, err
}

// driveOf is the session for the folder of `share`, or for the account's own drive with "".
func (f *Fs) driveOf(ctx context.Context, share string) (*drive.Session, error) {
	sess, err := f.session()
	if err != nil || share == "" {
		return sess, err
	}
	return sess.View(ctx, share)
}

// rootDrive is the drive holding the backend's root, and its share.
func (f *Fs) rootDrive(ctx context.Context) (*drive.Session, string, error) {
	id, err := f.dirCache.RootID(ctx, false)
	if err != nil {
		return nil, "", err
	}
	loc, err := f.locate(ctx, id)
	return loc.sess, loc.share, err
}

// isShareRoot: the folder is the shared one itself, which only its owner can move or delete.
func (l location) isShareRoot() bool {
	return l.share != "" && l.linkID == l.sess.RootLinkID()
}

// stillShared returns fs.ErrorDirNotFound when the shared folder itself is in its owner's trash or no longer shared. Its content would list as empty then, which reads as everything deleted.
func (l location) stillShared(ctx context.Context) error {
	if !l.isShareRoot() {
		return nil
	}
	item, err := l.sess.ItemByID(ctx, l.linkID)
	if err != nil {
		return l.notFoundIfRefused(err)
	}
	if item == nil {
		return fs.ErrorDirNotFound
	}
	return nil
}

// notFoundIfRefused makes Proton's refusal to show a folder of a share fs.ErrorDirNotFound: the owner withdrew it. The sync stops such a folder and changes nothing.
func (l location) notFoundIfRefused(err error) error {
	if l.share == "" || !drive.Refused(err) {
		return err
	}
	return fmt.Errorf("%w: %w", fs.ErrorDirNotFound, err)
}

// sharedList keeps the shared folders for the lookups that follow a listing, like listings does for a folder's items.
type sharedList struct {
	mu      sync.Mutex
	folders []drive.SharedFolder
	at      time.Time
}

func (l *sharedList) clear() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.folders, l.at = nil, time.Time{}
}

// sharedFolders lists the shared folders, from a recent listing unless `fresh`.
func (f *Fs) sharedFolders(ctx context.Context, fresh bool) ([]drive.SharedFolder, error) {
	l := f.shared
	l.mu.Lock()
	defer l.mu.Unlock()
	if !fresh && !l.at.IsZero() && time.Since(l.at) < listingTTL {
		return l.folders, nil
	}
	sess, err := f.session()
	if err != nil {
		return nil, err
	}
	folders, err := sess.SharedFolders(ctx)
	if err != nil {
		return nil, err
	}
	l.folders, l.at = folders, time.Now()
	return folders, nil
}

// sharedName is the folder's name below "Shared with me". It names the owner, so that a folder of the same name from somebody else can't take its place.
func (f *Fs) sharedName(folder *drive.SharedFolder) string {
	return f.opt.Enc.ToStandardName(folder.Name + " (" + folder.Owner + ")")
}

// exactSharedName tells apart folders of the same name and owner. A sync folder made with it stays valid once the other folder is gone.
func (f *Fs) exactSharedName(folder *drive.SharedFolder) string {
	return f.sharedName(folder) + " [" + folder.ShareID[:min(shortIDLen, len(folder.ShareID))] + "]"
}

// listShared lists "Shared with me", at path `dir`.
func (f *Fs) listShared(ctx context.Context, dir string) (fs.DirEntries, error) {
	folders, err := f.sharedFolders(ctx, true)
	if err != nil {
		return nil, err
	}
	count := map[string]int{}
	for i := range folders {
		if folders[i].Problem == nil {
			count[f.sharedName(&folders[i])]++
		}
	}
	var entries fs.DirEntries
	for i := range folders {
		folder := &folders[i]
		if folder.Problem != nil {
			fs.Errorf(f, "left out a folder shared with you: %v", folder.Problem)
			continue
		}
		name := f.sharedName(folder)
		if count[name] > 1 {
			name = f.exactSharedName(folder)
		}
		remote := path.Join(dir, name)
		f.dirCache.Put(remote, folderID(folder.ShareID, folder.LinkID))
		entries = append(entries, fs.NewDir(remote, folder.ModTime).SetID(folder.LinkID))
	}
	return entries, nil
}

// findShared finds the shared folder `leaf`. One name for several is an error: picking one could sync the wrong folder.
func (f *Fs) findShared(ctx context.Context, leaf string) (string, bool, error) {
	folders, err := f.sharedFolders(ctx, false)
	if err != nil {
		return "", false, err
	}
	var found []*drive.SharedFolder
	var problem error
	for i := range folders {
		folder := &folders[i]
		switch {
		case folder.Problem != nil:
			problem = folder.Problem
		case f.exactSharedName(folder) == leaf:
			return folderID(folder.ShareID, folder.LinkID), true, nil
		case f.sharedName(folder) == leaf:
			found = append(found, folder)
		}
	}
	switch {
	case len(found) == 1:
		return folderID(found[0].ShareID, found[0].LinkID), true, nil
	case len(found) > 1:
		return "", false, fmt.Errorf("%d folders named %q are shared with you now: remove this folder here and choose the right one again", len(found), leaf)
	case problem != nil:
		// It may be the one asked for.
		return "", false, fmt.Errorf("%q isn't among the folders shared with you that can be opened: %w", leaf, problem)
	}
	return "", false, nil
}

// inShared: `dir` can be in a shared folder, going by its path alone.
func (f *Fs) inShared(dir string) bool {
	full := path.Join(f.root, dir)
	return full == SharedWithMe || strings.HasPrefix(full, SharedWithMe+"/")
}

// shareLog is the change log of the owner's volume, as far as it concerns one shared folder.
type shareLog struct {
	f     *Fs
	share string
}

func (l shareLog) ChangesRoot(ctx context.Context, dir string) (string, error) {
	return l.f.ChangesRoot(ctx, dir)
}

func (l shareLog) LatestItemEvent(ctx context.Context) (string, error) {
	sess, err := l.f.driveOf(ctx, l.share)
	if err != nil {
		return "", err
	}
	return sess.LatestEventID(ctx)
}

func (l shareLog) ItemChangesSince(ctx context.Context, event string) (changes.ItemChanges, error) {
	sess, err := l.f.driveOf(ctx, l.share)
	if err != nil {
		return changes.ItemChanges{}, err
	}
	// An error makes the sync list the folder, which says that it is missing.
	if err := sess.CheckShare(ctx); err != nil {
		return changes.ItemChanges{}, err
	}
	return l.f.itemChangesSince(ctx, l.share, event)
}

// ItemLogFor returns the change log that covers folder `dir` and what tells it from the backend's others: each shared folder has its owner's. Folders of the account's own drive are told by their path, so a pass over them still costs no lookup.
func (f *Fs) ItemLogFor(ctx context.Context, dir string) (changes.ItemLog, string, error) {
	if !f.inShared(dir) {
		return f, "", nil
	}
	id, err := f.dirCache.FindDir(ctx, dir, false)
	if err != nil {
		return nil, "", err
	}
	if id == sharedWithMeID {
		return nil, "", errSharedLevel
	}
	share, _ := splitFolderID(id)
	if share == "" {
		return f, "", nil
	}
	return shareLog{f: f, share: share}, share, nil
}

var _ changes.FolderLogs = (*Fs)(nil)
