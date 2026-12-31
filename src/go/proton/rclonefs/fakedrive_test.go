package rclonefs

// A Proton Drive server for tests with several accounts that share folders with each other. It stores what the real client sends and checks who may see and change it. Where Proton's behaviour isn't known, it takes the least convenient one, e.g. a shared folder's link names the owner's folder above it.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"syncative/go/proton/drive"
	"syncative/go/proton/extras"

	api "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
	"github.com/rclone/rclone/fs"
)

const (
	viewer = 4
	editor = 6

	accountPass = "account passphrase"
)

type fakeDrive struct {
	t      *testing.T
	server *httptest.Server

	mu       sync.Mutex
	next     int
	accounts map[string]*account
	links    map[string]*fakeLink
	shares   map[string]*fakeShare
	events   map[string][]fakeEvent
	blocks   map[string][]byte
	// broken: requests ("GET /path") containing one of these are answered with `brokenBy`.
	broken   []string
	brokenBy refusal
	// changed counts the requests that change something, by account.
	changed map[string]int
}

type account struct {
	email     string
	volume    string
	mainShare string
	kr        *crypto.KeyRing
	private   string
	public    string
}

type fakeLink struct {
	extras.Child
	volume    string
	revisions []*fakeRevision
	// Known for the folders the test makes itself.
	passphrase string
	kr         *crypto.KeyRing
}

type fakeRevision struct {
	api.Revision
	XAttr string
}

type fakeShare struct {
	extras.Share
	kr *crypto.KeyRing
	// member is the account it is given to.
	member string
}

type fakeEvent struct {
	kind   api.LinkEventType
	linkID string
}

func newFakeDrive(t *testing.T, emails ...string) *fakeDrive {
	t.Helper()
	f := &fakeDrive{
		t: t, accounts: map[string]*account{}, links: map[string]*fakeLink{}, shares: map[string]*fakeShare{},
		events: map[string][]fakeEvent{}, blocks: map[string][]byte{}, changed: map[string]int{},
	}
	f.server = httptest.NewServer(f.routes())
	t.Cleanup(f.server.Close)
	fakeProton(t)
	resume = func(ctx context.Context, cred drive.ReusableCredential, onRenewal func(drive.ReusableCredential)) (*drive.Session, error) {
		return drive.ResumeAt(ctx, f.server.URL, cred, onRenewal)
	}
	for _, email := range emails {
		f.addAccount(email)
	}
	return f
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func (f *fakeDrive) id(kind string) string {
	f.next++
	// Like Proton's: base64 with its padding, and the first characters differ.
	return base64.URLEncoding.EncodeToString([]byte(fmt.Sprintf("%04d-%s", f.next, kind)))
}

// newKeys makes a key locked with a random passphrase, which is encrypted to `parent` and signed by `signer`.
func (f *fakeDrive) newKeys(parent, signer *crypto.KeyRing) (locked, passphrase, signature, plain string, kr *crypto.KeyRing) {
	f.t.Helper()
	plain = base64.StdEncoding.EncodeToString(must[[]byte](f.t)(crypto.RandomToken(32)))
	key := must[*crypto.Key](f.t)(crypto.GenerateKey("Drive key", "noreply@protonmail.com", "x25519", 0))
	locked = must[string](f.t)(must[*crypto.Key](f.t)(key.Lock([]byte(plain))).Armor())
	message := crypto.NewPlainMessageFromString(plain)
	passphrase = must[string](f.t)(must[*crypto.PGPMessage](f.t)(parent.Encrypt(message, nil)).GetArmored())
	signature = must[string](f.t)(must[*crypto.PGPSignature](f.t)(signer.SignDetached(message)).GetArmored())
	return locked, passphrase, signature, plain, must[*crypto.KeyRing](f.t)(crypto.NewKeyRing(key))
}

func (f *fakeDrive) addAccount(email string) {
	f.t.Helper()
	key := must[*crypto.Key](f.t)(crypto.GenerateKey(email, email, "x25519", 0))
	a := &account{
		email: email, volume: f.id("volume"),
		kr:      must[*crypto.KeyRing](f.t)(crypto.NewKeyRing(key)),
		private: must[string](f.t)(must[*crypto.Key](f.t)(key.Lock([]byte(accountPass))).Armor()),
		public:  must[string](f.t)(key.GetArmoredPublicKey()),
	}
	f.accounts[email] = a
	share := f.newShare(a, a, "", editor, api.ShareTypeMain)
	a.mainShare = share.ShareID
	root := f.newFolder(a, "", "root", share.kr)
	share.LinkID = root.LinkID
}

func (f *fakeDrive) newShare(owner, member *account, linkID string, permissions int, kind api.ShareType) *fakeShare {
	f.t.Helper()
	locked, passphrase, signature, _, kr := f.newKeys(member.kr, owner.kr)
	share := &fakeShare{member: member.email, kr: kr}
	share.ShareID, share.VolumeID, share.LinkID, share.Type, share.State = f.id("share"), owner.volume, linkID, kind, api.ShareStateActive
	share.Creator, share.AddressID = owner.email, member.email
	if kind == api.ShareTypeMain {
		share.Flags = api.PrimaryShare
	}
	share.Key, share.Passphrase, share.PassphraseSignature = locked, passphrase, signature
	share.Memberships = []extras.Membership{{AddressID: member.email, Permissions: permissions}}
	f.shares[share.ShareID] = share
	return share
}

func (f *fakeDrive) newFolder(owner *account, parentID, name string, parentKR *crypto.KeyRing) *fakeLink {
	f.t.Helper()
	link := &fakeLink{volume: owner.volume}
	link.LinkID, link.ParentLinkID, link.Type, link.State = f.id("folder"), parentID, api.LinkTypeFolder, api.LinkStateActive
	link.CreateTime, link.ModifyTime = time.Now().Unix(), time.Now().Unix()
	link.NodeKey, link.NodePassphrase, link.NodePassphraseSignature, link.passphrase, link.kr = f.newKeys(parentKR, owner.kr)
	link.Name = must[string](f.t)(extras.EncryptName(name, owner.kr, parentKR))
	link.SignatureEmail, link.NameSignatureEmail = owner.email, owner.email
	var req api.CreateFolderReq
	if err := extras.SetCreateFolderNodeHashKey(&req, link.kr); err != nil {
		f.t.Fatal(err)
	}
	link.FolderProperties = &api.FolderProperties{NodeHashKey: req.NodeHashKey}
	f.links[link.LinkID] = link
	return link
}

// folder makes a folder of `owner` in `parentID`, "" for the top of the drive.
func (f *fakeDrive) folder(owner, parentID, name string) string {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.accounts[owner]
	if parentID == "" {
		parentID = f.shares[a.mainShare].LinkID
	}
	link := f.newFolder(a, parentID, name, f.links[parentID].kr)
	f.event(link, api.LinkEventCreate)
	return link.LinkID
}

// share gives `linkID` of `owner` to `member` and returns the share's ID.
func (f *fakeDrive) share(owner, linkID, member string, permissions int) string {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.newShare(f.accounts[owner], f.accounts[member], linkID, permissions, api.ShareTypeStandard).ShareID
}

func (f *fakeDrive) withdraw(shareID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.shares, shareID)
}

func (f *fakeDrive) setState(linkID string, state api.LinkState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.links[linkID].State = state
	f.event(f.links[linkID], api.LinkEventUpdate)
}

func (f *fakeDrive) breakRequests(by refusal, requests ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.broken, f.brokenBy = requests, by
}

func (f *fakeDrive) changesBy(email string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.changed[email]
}

// signedIn is the backend of `remote`, signed in as `email`, at `root`.
func (f *fakeDrive) signedIn(remote, email, root string) *Fs {
	f.t.Helper()
	text := must[[]byte](f.t)(json.Marshal(drive.ReusableCredential{UID: email, AccessToken: "access", RefreshToken: "refresh", SaltedKeyPass: base64.StdEncoding.EncodeToString([]byte(accountPass))}))
	signInWith(f.t, remote, string(text))
	f.t.Cleanup(func() { Forget(remote) })
	return f.backend(remote, root)
}

func (f *fakeDrive) backend(remote, root string) *Fs {
	f.t.Helper()
	return must[fs.Fs](f.t)(fs.NewFs(context.Background(), remote+":"+root)).(*Fs)
}

func (f *fakeDrive) event(link *fakeLink, kind api.LinkEventType) {
	f.events[link.volume] = append(f.events[link.volume], fakeEvent{kind, link.LinkID})
}

// within tells whether `linkID` is `top` or below it.
func (f *fakeDrive) within(linkID, top string) bool {
	for linkID != "" {
		if linkID == top {
			return true
		}
		link, ok := f.links[linkID]
		if !ok {
			return false
		}
		linkID = link.ParentLinkID
	}
	return false
}

// contextShare is the share through which `email` reaches the link; nil for none.
func (f *fakeDrive) contextShare(email, linkID string) *fakeShare {
	if main := f.shares[f.accounts[email].mainShare]; f.within(linkID, main.LinkID) {
		return main
	}
	for _, share := range f.shares {
		if share.member == email && f.within(linkID, share.LinkID) {
			return share
		}
	}
	return nil
}

// seen is the link as share `share` shows it: the shared folder's own key and name are encrypted to the share's key.
func (f *fakeDrive) seen(link *fakeLink, share *fakeShare) extras.Child {
	out := link.Child
	if share != nil && share.Type != api.ShareTypeMain && link.LinkID == share.LinkID {
		owner := f.accounts[share.Creator]
		message, err := share.kr.Encrypt(crypto.NewPlainMessageFromString(link.passphrase), nil)
		if err != nil {
			f.t.Error(err)
			return out
		}
		out.NodePassphrase, _ = message.GetArmored()
		name, err := link.GetName(f.links[link.ParentLinkID].kr, nil)
		if err != nil {
			f.t.Error(err)
		}
		out.Name, _ = extras.EncryptName(name, owner.kr, share.kr)
	}
	return out
}

type refusal struct {
	status, code int
	message      string
}

var (
	notThere  = refusal{http.StatusUnprocessableEntity, 2501, "File or folder not found"}
	forbidden = refusal{http.StatusUnprocessableEntity, 2011, "Insufficient permissions"}
	taken     = refusal{http.StatusUnprocessableEntity, 2500, "A file or folder with that name already exists"}
	down      = refusal{http.StatusInternalServerError, 0, "Internal server error"}
	captcha   = refusal{http.StatusUnprocessableEntity, 9001, "For security reasons, please complete CAPTCHA"}
)

type call struct {
	*http.Request
	email string
}

func (c call) decode(v any) {
	if err := json.NewDecoder(c.Body).Decode(v); err != nil {
		panic(notThere)
	}
}

// reach returns the call's share and link and refuses what the account may not see or, with `write`, change.
func (f *fakeDrive) reach(c call, linkID string, write bool) (*fakeShare, *fakeLink) {
	var share *fakeShare
	if id := c.PathValue("share"); id != "" {
		share = f.shares[id]
	} else {
		share = f.contextShare(c.email, linkID)
	}
	link := f.links[linkID]
	if share == nil || share.member != c.email || link == nil || !f.within(linkID, share.LinkID) {
		panic(notThere)
	}
	if write {
		if share.Memberships[0].Permissions&extras.PermissionWrite == 0 {
			panic(forbidden)
		}
		f.changed[c.email]++
	}
	return share, link
}

func (f *fakeDrive) children(linkID string) []*fakeLink {
	var out []*fakeLink
	for _, link := range f.links {
		if link.ParentLinkID == linkID && link.State != api.LinkStateDeleted {
			out = append(out, link)
		}
	}
	return out
}

func (f *fakeDrive) refuseTaken(parentID, hash string) {
	for _, link := range f.children(parentID) {
		if link.Hash == hash {
			panic(taken)
		}
	}
}

func (l *fakeLink) revision(id string) *fakeRevision {
	for _, r := range l.revisions {
		if r.ID == id {
			return r
		}
	}
	panic(notThere)
}

func (f *fakeDrive) signedBy(c call, share *fakeShare, address string) {
	if address != c.email {
		f.t.Errorf("%s signs as %q", c.email, address)
	}
	if share.AddressID != c.email {
		f.t.Errorf("%s writes with a share of %s", c.email, share.AddressID)
	}
}

func (f *fakeDrive) routes() http.Handler {
	mux := http.NewServeMux()
	handle := func(pattern string, answer func(c call) map[string]any) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			defer f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			defer func() {
				if refused, ok := recover().(refusal); ok {
					w.WriteHeader(refused.status)
					_ = json.NewEncoder(w).Encode(map[string]any{"Code": refused.code, "Error": refused.message})
				}
			}()
			for _, broken := range f.broken {
				if strings.Contains(r.Method+" "+r.URL.Path, broken) {
					panic(f.brokenBy)
				}
			}
			c := call{r, r.Header.Get("x-pm-uid")}
			if f.accounts[c.email] == nil && !strings.HasPrefix(r.URL.Path, "/block/") {
				panic(refusal{http.StatusUnauthorized, 401, "Invalid access token"})
			}
			body := answer(c)
			if body == nil {
				body = map[string]any{}
			}
			body["Code"] = 1000
			_ = json.NewEncoder(w).Encode(body)
		})
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusNotFound)
	})

	key := func(a *account) []any {
		return []any{map[string]any{"ID": "key", "PrivateKey": a.private, "Primary": 1, "Active": 1, "Flags": 3}}
	}
	handle("GET /core/v4/users", func(c call) map[string]any {
		return map[string]any{"User": map[string]any{"ID": c.email, "Email": c.email, "Keys": key(f.accounts[c.email])}}
	})
	handle("GET /core/v4/addresses", func(c call) map[string]any {
		return map[string]any{"Addresses": []any{map[string]any{"ID": c.email, "Email": c.email, "Status": 1, "Keys": key(f.accounts[c.email])}}}
	})
	handle("GET /core/v4/keys/all", func(c call) map[string]any {
		a := f.accounts[c.URL.Query().Get("Email")]
		if a == nil {
			panic(refusal{http.StatusUnprocessableEntity, 33102, "This address does not exist"})
		}
		return map[string]any{"Address": map[string]any{"Keys": []any{map[string]any{"PublicKey": a.public}}}}
	})
	handle("GET /drive/volumes", func(c call) map[string]any {
		a := f.accounts[c.email]
		return map[string]any{"Volumes": []any{map[string]any{"VolumeID": a.volume, "State": api.VolumeStateActive, "Share": map[string]any{"ShareID": a.mainShare}}}}
	})
	handle("GET /drive/shares", func(c call) map[string]any {
		return map[string]any{"Shares": []any{f.shares[f.accounts[c.email].mainShare].ShareMetadata}}
	})
	handle("GET /drive/shares/{share}", func(c call) map[string]any {
		share := f.shares[c.PathValue("share")]
		if share == nil || share.member != c.email {
			panic(notThere)
		}
		return flat(f.t, share.Share)
	})
	handle("GET /drive/v2/sharedwithme", func(c call) map[string]any {
		// One per page, with a shared file among them.
		all := []extras.SharedLink{{ShareID: "file", LinkID: "file", ShareTargetType: 2}}
		for _, share := range f.shares {
			if share.member == c.email && share.Type == api.ShareTypeStandard {
				all = append(all, extras.SharedLink{VolumeID: share.VolumeID, ShareID: share.ShareID, LinkID: share.LinkID, ShareTargetType: 1})
			}
		}
		sortLinks(all)
		from, _ := strconv.Atoi(c.URL.Query().Get("AnchorID"))
		return map[string]any{"Links": all[from : from+1], "AnchorID": strconv.Itoa(from + 1), "More": from+1 < len(all)}
	})
	handle("GET /drive/shares/{share}/links/{link}", func(c call) map[string]any {
		share, link := f.reach(c, c.PathValue("link"), false)
		return map[string]any{"Link": f.seen(link, share)}
	})
	handle("GET /drive/shares/{share}/folders/{link}/children", func(c call) map[string]any {
		share, link := f.reach(c, c.PathValue("link"), false)
		links := []extras.Child{}
		if c.URL.Query().Get("Page") == "0" {
			for _, child := range f.children(link.LinkID) {
				links = append(links, f.seen(child, share))
			}
		}
		return map[string]any{"Links": links}
	})
	handle("POST /drive/shares/{share}/folders", func(c call) map[string]any {
		var req api.CreateFolderReq
		c.decode(&req)
		share, parent := f.reach(c, req.ParentLinkID, true)
		f.signedBy(c, share, req.SignatureAddress)
		f.refuseTaken(parent.LinkID, req.Hash)
		link := f.newLink(parent, api.LinkTypeFolder, api.LinkStateActive, req.Name, req.Hash, req.NodeKey, req.NodePassphrase, req.NodePassphraseSignature, req.SignatureAddress)
		link.FolderProperties = &api.FolderProperties{NodeHashKey: req.NodeHashKey}
		f.event(link, api.LinkEventCreate)
		return map[string]any{"Folder": map[string]any{"ID": link.LinkID}}
	})
	handle("POST /drive/shares/{share}/files", func(c call) map[string]any {
		var req api.CreateFileReq
		c.decode(&req)
		share, parent := f.reach(c, req.ParentLinkID, true)
		f.signedBy(c, share, req.SignatureAddress)
		f.refuseTaken(parent.LinkID, req.Hash)
		link := f.newLink(parent, api.LinkTypeFile, api.LinkStateDraft, req.Name, req.Hash, req.NodeKey, req.NodePassphrase, req.NodePassphraseSignature, req.SignatureAddress)
		link.FileProperties = &api.FileProperties{ContentKeyPacket: req.ContentKeyPacket, ContentKeyPacketSignature: req.ContentKeyPacketSignature}
		return map[string]any{"File": map[string]any{"ID": link.LinkID, "RevisionID": f.newRevision(link).ID}}
	})
	const revisions = "/drive/shares/{share}/files/{link}/revisions"
	handle("GET "+revisions, func(c call) map[string]any {
		_, link := f.reach(c, c.PathValue("link"), false)
		var list []api.RevisionMetadata
		for _, r := range link.revisions {
			list = append(list, r.RevisionMetadata)
		}
		return map[string]any{"Revisions": list}
	})
	handle("POST "+revisions, func(c call) map[string]any {
		_, link := f.reach(c, c.PathValue("link"), true)
		for _, r := range link.revisions {
			if r.State == api.RevisionStateDraft {
				panic(taken)
			}
		}
		return map[string]any{"Revision": map[string]any{"ID": f.newRevision(link).ID}}
	})
	handle("GET "+revisions+"/{revision}", func(c call) map[string]any {
		_, link := f.reach(c, c.PathValue("link"), false)
		return map[string]any{"Revision": flat(f.t, *link.revision(c.PathValue("revision")))}
	})
	handle("PUT "+revisions+"/{revision}", func(c call) map[string]any {
		var req extras.CommitRevisionReq
		c.decode(&req)
		share, link := f.reach(c, c.PathValue("link"), true)
		f.signedBy(c, share, req.SignatureAddress)
		revision := link.revision(c.PathValue("revision"))
		for _, r := range link.revisions {
			if r.State == api.RevisionStateActive {
				r.State = api.RevisionStateObsolete
			}
		}
		revision.State, revision.XAttr, revision.SignatureEmail = api.RevisionStateActive, req.XAttr, req.SignatureAddress
		link.State, link.XAttr, link.FileProperties.ActiveRevision = api.LinkStateActive, req.XAttr, revision.RevisionMetadata
		f.event(link, api.LinkEventUpdate)
		return nil
	})
	handle("DELETE "+revisions+"/{revision}", func(c call) map[string]any {
		_, link := f.reach(c, c.PathValue("link"), true)
		gone := link.revision(c.PathValue("revision"))
		var left []*fakeRevision
		for _, r := range link.revisions {
			if r != gone {
				left = append(left, r)
			}
		}
		link.revisions = left
		return nil
	})
	for path, state := range map[string]api.LinkState{"trash_multiple": api.LinkStateTrashed, "delete_multiple": api.LinkStateDeleted} {
		handle("POST /drive/shares/{share}/folders/{link}/"+path, func(c call) map[string]any {
			var req struct{ LinkIDs []string }
			c.decode(&req)
			var responses []any
			for _, id := range req.LinkIDs {
				_, link := f.reach(c, id, true)
				link.State = state
				f.event(link, api.LinkEventUpdate)
				responses = append(responses, map[string]any{"LinkID": id, "Response": map[string]any{"Code": 1000}})
			}
			return map[string]any{"Responses": responses}
		})
	}
	const volumeLink = "/drive/v2/volumes/{volume}/links/{link}"
	handle("PUT "+volumeLink+"/rename", func(c call) map[string]any {
		var req extras.RenameLinkReq
		c.decode(&req)
		share, link := f.reach(c, c.PathValue("link"), true)
		f.signedBy(c, share, req.NameSignatureEmail)
		f.refuseTaken(link.ParentLinkID, req.Hash)
		link.Name, link.Hash, link.NameSignatureEmail = req.Name, req.Hash, req.NameSignatureEmail
		f.event(link, api.LinkEventUpdateMetadata)
		return nil
	})
	handle("PUT "+volumeLink+"/move", func(c call) map[string]any {
		var req extras.MoveLinkReq
		c.decode(&req)
		share, link := f.reach(c, c.PathValue("link"), true)
		if to, parent := f.reach(c, req.ParentLinkID, true); to != share || parent.volume != link.volume {
			f.t.Errorf("a move from one share to another")
		}
		f.signedBy(c, share, req.NameSignatureEmail)
		f.refuseTaken(req.ParentLinkID, req.Hash)
		link.ParentLinkID, link.NodePassphrase = req.ParentLinkID, req.NodePassphrase
		link.Name, link.Hash, link.NameSignatureEmail = req.Name, req.Hash, req.NameSignatureEmail
		f.event(link, api.LinkEventUpdateMetadata)
		return nil
	})
	handle("GET "+volumeLink+"/revisions/{revision}/verification", func(c call) map[string]any {
		_, link := f.reach(c, c.PathValue("link"), false)
		if c.PathValue("volume") != link.volume {
			f.t.Errorf("%s names another volume than the link's", c.URL.Path)
		}
		return map[string]any{"VerificationCode": base64.StdEncoding.EncodeToString(make([]byte, 32)), "ContentKeyPacket": link.FileProperties.ContentKeyPacket}
	})
	handle("POST /drive/blocks", func(c call) map[string]any {
		var req extras.BlockUploadReq
		c.decode(&req)
		share, link := f.shares[req.ShareID], f.links[req.LinkID]
		if share == nil || share.member != c.email || req.AddressID != share.AddressID || !f.within(req.LinkID, share.LinkID) {
			f.t.Errorf("blocks of %s for share %s with address %s", c.email, req.ShareID, req.AddressID)
			panic(notThere)
		}
		revision := link.revision(req.RevisionID)
		var links []api.BlockUploadLink
		for _, info := range req.BlockList {
			url := f.server.URL + "/block/" + f.id("block")
			revision.Blocks = append(revision.Blocks, api.Block{Index: info.Index, BareURL: url, Token: "token", Hash: info.Hash, EncSignature: info.EncSignature, SignatureEmail: c.email})
			links = append(links, api.BlockUploadLink{BareURL: url, Token: "token"})
		}
		return map[string]any{"UploadLinks": links}
	})
	handle("POST /block/{block}", func(c call) map[string]any {
		file, _, err := c.FormFile("Block")
		if err != nil {
			f.t.Error(err)
			return nil
		}
		f.blocks[c.PathValue("block")], _ = io.ReadAll(file)
		return nil
	})
	mux.HandleFunc("GET /block/{block}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_, _ = w.Write(f.blocks[r.PathValue("block")])
	})
	volumeSeen := func(c call) string {
		volume := c.PathValue("volume")
		for _, share := range f.shares {
			if share.member == c.email && share.VolumeID == volume {
				return volume
			}
		}
		panic(notThere)
	}
	handle("GET /drive/volumes/{volume}/events/latest", func(c call) map[string]any {
		return map[string]any{"EventID": strconv.Itoa(len(f.events[volumeSeen(c)]))}
	})
	handle("GET /drive/volumes/{volume}/events/{event}", func(c call) map[string]any {
		log := f.events[volumeSeen(c)]
		from, err := strconv.Atoi(c.PathValue("event"))
		if err != nil || from > len(log) {
			panic(notThere)
		}
		events := []any{}
		for _, ev := range log[from:] {
			link := f.links[ev.linkID]
			share := f.contextShare(c.email, link.LinkID)
			switch {
			case share == nil:
				// Out of the account's reach by now.
				events = append(events, map[string]any{"EventType": api.LinkEventDelete, "Link": map[string]any{"LinkID": link.LinkID}})
			default:
				events = append(events, map[string]any{"EventType": ev.kind, "ContextShareID": share.ShareID, "Link": f.seen(link, share)})
			}
		}
		return map[string]any{"EventID": strconv.Itoa(len(log)), "Events": events, "More": 0, "Refresh": 0}
	})
	return mux
}

func (f *fakeDrive) newLink(parent *fakeLink, kind api.LinkType, state api.LinkState, name, hash, key, passphrase, signature, signer string) *fakeLink {
	link := &fakeLink{volume: parent.volume}
	link.LinkID, link.ParentLinkID, link.Type, link.State = f.id("link"), parent.LinkID, kind, state
	link.Name, link.Hash, link.NodeKey, link.NodePassphrase, link.NodePassphraseSignature = name, hash, key, passphrase, signature
	link.SignatureEmail, link.NameSignatureEmail = signer, signer
	link.CreateTime, link.ModifyTime = time.Now().Unix(), time.Now().Unix()
	f.links[link.LinkID] = link
	return link
}

// newRevision begins a revision, which doesn't say who made it until it is committed.
func (f *fakeDrive) newRevision(link *fakeLink) *fakeRevision {
	r := &fakeRevision{}
	r.ID, r.State, r.CreateTime = f.id("revision"), api.RevisionStateDraft, time.Now().Unix()
	link.revisions = append(link.revisions, r)
	return r
}

func sortLinks(links []extras.SharedLink) {
	for i := range links {
		for j := i; j > 0 && links[j].ShareID < links[j-1].ShareID; j-- {
			links[j], links[j-1] = links[j-1], links[j]
		}
	}
}

// flat is `v` as the fields of an answer.
func flat(t *testing.T, v any) map[string]any {
	text, err := json.Marshal(v)
	if err != nil {
		t.Error(err)
	}
	out := map[string]any{}
	if err := json.Unmarshal(text, &out); err != nil {
		t.Error(err)
	}
	return out
}
