package drive

// Folders that other accounts share with this one. Each is reached through a view: a Session with the same sign-in whose drive is the shared folder, with the share's key, the owner's volume and the address the folder is shared with. Everything the package does with the account's own drive works on a view too; what differs asks isView. See doc/providers/proton.md.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"syncative/go/proton/extras"

	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

const (
	// maxSharesAtOnce is how many shared folders are opened at the same time, each with two requests.
	maxSharesAtOnce = 4
	// foreignDraftAge is when an unfinished upload somebody left in a shared folder counts as abandoned.
	foreignDraftAge = 12 * time.Hour
)

// ShareCheckInterval is how often a view asks whether its folder is still shared, and with which rights; tests shorten it.
var ShareCheckInterval = time.Minute

var (
	// ErrViewOnly is the error of every change in a shared folder this account may only view.
	ErrViewOnly = errors.New("you can only view this shared folder: ask its owner for edit access, or sync it as a local backup")
	// ErrUploadInProgress: another member may be uploading the same file; removing their draft would break it.
	ErrUploadInProgress = errors.New("somebody else seems to be uploading this file to the shared folder; it is tried again later")

	// errShareUnreadable marks a shared folder whose keys don't open it, as opposed to a request that failed.
	errShareUnreadable = errors.New("can't open the shared folder")
)

// sharedView is the view of one share, opened on first use.
type sharedView struct {
	mu   sync.Mutex
	sess *Session
}

// SharedFolder is a folder another account shares with this one.
type SharedFolder struct {
	ShareID string
	// LinkID is the folder itself, the root of its view.
	LinkID string
	// Name and Owner, the address that shares it; empty with a Problem.
	Name  string
	Owner string
	// ModTime as for any other folder, see Item.ModTime.
	ModTime time.Time
	// Problem: why this one can't be opened; the others can be used all the same.
	Problem error
}

// isView: the session's drive is a folder of another account.
func (s *Session) isView() bool { return s.parent != nil }

// View returns the session for the folder of share `shareID`, the same one on every call. Closing the session closes its views.
func (s *Session) View(ctx context.Context, shareID string) (*Session, error) {
	view, _, err := s.view(ctx, shareID)
	return view, err
}

// view is View; `opened` tells that this call opened it, so that its root link is fresh.
func (s *Session) view(ctx context.Context, shareID string) (view *Session, opened bool, err error) {
	if s.isView() {
		return nil, false, errors.New("a shared folder has no shared folders of its own")
	}
	s.viewsMu.Lock()
	entry, ok := s.views[shareID]
	if !ok {
		if s.views == nil {
			s.views = make(map[string]*sharedView)
		}
		entry = &sharedView{}
		s.views[shareID] = entry
	}
	s.viewsMu.Unlock()
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.sess != nil {
		return entry.sess, false, nil
	}
	if entry.sess, err = s.openShare(ctx, shareID); err != nil {
		return nil, false, err
	}
	return entry.sess, true, nil
}

// openShare makes the view of share `shareID`.
func (s *Session) openShare(ctx context.Context, shareID string) (*Session, error) {
	share, err := extras.GetShare(ctx, s.protonextAuth(), shareID)
	if err != nil {
		return nil, err
	}
	member, known := share.Membership()
	if share.AddressID == "" {
		share.AddressID = member.AddressID
	}
	addrKR, ok := s.addrKRs[share.AddressID]
	if !ok {
		return nil, fmt.Errorf("%w: this account has no key for the address it is shared with", errShareUnreadable)
	}
	var address string
	for email, a := range s.addrs {
		if a.ID == share.AddressID {
			address = email
		}
	}
	if address == "" {
		return nil, fmt.Errorf("%w: this account doesn't have the address it is shared with", errShareUnreadable)
	}

	// The passphrase is encrypted to this account's address and signed by whoever shared the folder. Like a node key it needs a verified signer: whoever made the share's key can read what is uploaded with it.
	var shareKR *crypto.KeyRing
	err = s.checkSigned(ctx, share.Creator, nil, func(keys *crypto.KeyRing) (err error) {
		shareKR, err = getKeyRing(addrKR, keys, share.Key, share.Passphrase, share.PassphraseSignature)
		return err
	})
	if err != nil {
		var lookup *signerLookupError
		if ctx.Err() != nil || errors.As(err, &lookup) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", errShareUnreadable, signedBy("a shared folder's key", share.Creator, err))
	}

	view := &Session{
		parent:           s,
		c:                s.c,
		addrKRs:          s.addrKRs,
		addrs:            s.addrs,
		ownKeys:          s.ownKeys,
		mainShare:        &share.Share,
		mainShareKR:      shareKR,
		defaultAddrKR:    addrKR,
		signatureAddress: address,
		volumeID:         share.VolumeID,
		linkCache:        make(map[string]extras.Link),
		krCache:          make(map[string]*crypto.KeyRing),
		attrCache:        make(map[string]*FileAttrs),
		warnedGhosts:     make(map[string]struct{}),
		viewOnly:         known && member.Permissions&extras.PermissionWrite == 0,
		shareCheckedAt:   time.Now(),
	}
	// refreshLink knows the root by its ID.
	view.rootLink = &extras.Link{Link: proton.Link{LinkID: share.LinkID}}
	root, err := view.refreshLink(ctx, share.LinkID)
	if err != nil {
		return nil, err
	}
	if root.Type != proton.LinkTypeFolder {
		return nil, fmt.Errorf("%w: it isn't a folder", errShareUnreadable)
	}
	view.rootLink = &root
	return view, nil
}

// SharedFolders lists the folders other accounts share with this one, by name, fresh from the API. One that can't be opened comes with its Problem; an error means that the list isn't known, never that there are none.
func (s *Session) SharedFolders(ctx context.Context) ([]SharedFolder, error) {
	links, err := extras.ListSharedFolders(ctx, s.protonextAuth())
	if err != nil {
		return nil, fmt.Errorf("shared with me: %w", err)
	}
	found := make([]*SharedFolder, len(links))
	errs := make([]error, len(links))
	slots := make(chan struct{}, maxSharesAtOnce)
	var wg sync.WaitGroup
	for i, link := range links {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			found[i], errs[i] = s.sharedFolder(ctx, link.ShareID)
		}()
	}
	wg.Wait()
	var out []SharedFolder
	for i, folder := range found {
		if err := errs[i]; err != nil {
			if ctx.Err() != nil || !shareRefused(err) {
				return nil, fmt.Errorf("shared with me: %w", err)
			}
			folder = &SharedFolder{ShareID: links[i].ShareID, Problem: err}
		}
		if folder != nil {
			out = append(out, *folder)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := &out[i], &out[j]
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if a.Owner != b.Owner {
			return a.Owner < b.Owner
		}
		return a.ShareID < b.ShareID
	})
	return out, nil
}

// sharedFolder describes the folder of share `shareID`; nil when its owner put it into the trash.
func (s *Session) sharedFolder(ctx context.Context, shareID string) (*SharedFolder, error) {
	view, opened, err := s.view(ctx, shareID)
	if err != nil {
		return nil, err
	}
	root := *view.rootLink
	if !opened {
		if root, err = view.refreshLink(ctx, view.RootLinkID()); err != nil {
			return nil, err
		}
	}
	if root.State != proton.LinkStateActive {
		return nil, nil
	}
	name, err := view.linkName(ctx, &root, view.mainShareKR)
	if err != nil {
		var lookup *signerLookupError
		if ctx.Err() != nil || errors.As(err, &lookup) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", errShareUnreadable, err)
	}
	return &SharedFolder{ShareID: shareID, LinkID: root.LinkID, Name: name, Owner: view.mainShare.Creator, ModTime: time.Unix(stableModTime(&root), 0)}, nil
}

// shareRefused tells a shared folder that this account can't open, whatever happens to the others, from a request that failed.
func shareRefused(err error) bool {
	return errors.Is(err, errShareUnreadable) || Refused(err)
}

// Proton's codes for something that isn't there, or not for this account (ErrorCode in its SDK).
const (
	codeNoPermission = proton.Code(2011)
	codeNotExists    = proton.Code(2501)
)

// Refused: Proton answered that this account can't have what it asked for, as for a link outside the share or one that is gone. Only by its code: the statuses that come with it, 422 above all, also stand for a CAPTCHA or a blocked client, and what Refused says can delete local files.
func Refused(err error) bool {
	var apiErr *proton.APIError
	return errors.As(err, &apiErr) && (apiErr.Code == codeNoPermission || apiErr.Code == codeNotExists)
}

// requireWrite returns ErrViewOnly for a shared folder this account may only view, before a change is prepared that Proton would refuse.
func (s *Session) requireWrite(ctx context.Context) error {
	if !s.isView() {
		return nil
	}
	if err := s.CheckShare(ctx); err != nil {
		return err
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if s.viewOnly {
		return ErrViewOnly
	}
	return nil
}

// CheckShare asks at most once per ShareCheckInterval whether the view's folder is still shared with this account, and learns its rights there. The owner's event log needn't tell: as long as they share another folder, it stays readable. A withdrawn folder gives an error that is Refused.
func (s *Session) CheckShare(ctx context.Context) error {
	if !s.isView() {
		return nil
	}
	s.cacheMu.Lock()
	recent := time.Since(s.shareCheckedAt) < ShareCheckInterval
	s.cacheMu.Unlock()
	if recent {
		return nil
	}
	share, err := extras.GetShare(ctx, s.protonextAuth(), s.mainShare.ShareID)
	if err != nil {
		return err
	}
	member, known := share.Membership()
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	s.viewOnly, s.shareCheckedAt = known && member.Permissions&extras.PermissionWrite == 0, time.Now()
	return nil
}

// noteDraft remembers the unfinished upload `id`, a file or a revision, as this session's own.
func (s *Session) noteDraft(id string) {
	if !s.isView() {
		return
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if s.ownDrafts == nil {
		s.ownDrafts = make(map[string]struct{})
	}
	s.ownDrafts[id] = struct{}{}
}

// mayDropDraft: the unfinished upload `id` in the way of a new one can be removed. In the account's own drive always; in a shared folder only one this session or this account's address made, or, where Proton doesn't say who did, an old one.
func (s *Session) mayDropDraft(id, signer string, created int64) bool {
	if !s.isView() || signer == s.signatureAddress {
		return true
	}
	s.cacheMu.Lock()
	_, own := s.ownDrafts[id]
	s.cacheMu.Unlock()
	if own {
		return true
	}
	return signer == "" && created != 0 && time.Since(time.Unix(created, 0)) > foreignDraftAge
}

// holds tells whether link `linkID` lies in the session's drive, by the folders above it. `elsewhere` says that Proton placed the link in another share: then a refusal to show a folder means it lies outside; else it is an error, as is everything that leaves the answer open.
func (s *Session) holds(ctx context.Context, linkID string, elsewhere bool) (bool, error) {
	seen := map[string]struct{}{}
	for linkID != s.RootLinkID() {
		if linkID == "" {
			// The top of another share or of the owner's drive.
			return false, nil
		}
		if _, again := seen[linkID]; again {
			return false, fmt.Errorf("the folders above %s form a circle", linkID)
		}
		seen[linkID] = struct{}{}
		link, err := s.getLink(ctx, linkID)
		if err != nil {
			if elsewhere && Refused(err) {
				return false, nil
			}
			return false, err
		}
		linkID = link.ParentLinkID
	}
	return true, nil
}

// closeViews wipes the views' keys.
func (s *Session) closeViews() {
	s.viewsMu.Lock()
	views := s.views
	s.views = nil
	s.viewsMu.Unlock()
	for _, entry := range views {
		entry.mu.Lock()
		if entry.sess != nil {
			entry.sess.Close()
		}
		entry.mu.Unlock()
	}
}
