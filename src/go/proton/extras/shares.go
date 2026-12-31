package extras

// Folders that other accounts share with this one: upstream lists only the account's own shares, and its Share drops the account's rights in it. Shapes follow Proton's Drive SDK (github.com/ProtonDriveApps/sdk, client/js/src/internal/sharing/apiService.ts and internal/shares/apiService.ts).

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/ProtonMail/go-proton-api"
)

// shareTargetFolder is the ShareTargetType of a shared folder; the others are single files, photo albums and Proton's documents.
const shareTargetFolder = 1

// PermissionWrite is the bit of Membership.Permissions for changing things: a viewer has 4, an editor 6, an admin 22.
const PermissionWrite = 2

// SharedLink is an item another account shares with this one.
type SharedLink struct {
	VolumeID        string
	ShareID         string
	LinkID          string
	ShareTargetType int
}

// Membership is this account's part in a share.
type Membership struct {
	AddressID   string
	Permissions int
}

// flag is a boolean of the API: newer endpoints like this one send true and false, older ones 1 and 0, the only form upstream's Bool reads.
type flag bool

func (f *flag) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case "true", "1":
		*f = true
	case "false", "0", "null":
		*f = false
	default:
		return fmt.Errorf("%s isn't a boolean", data)
	}
	return nil
}

// Share is upstream's Share with this account's memberships.
type Share struct {
	proton.Share
	Memberships []Membership
}

// Membership returns the membership of the address the share was given to; false when the server named none.
func (s *Share) Membership() (Membership, bool) {
	for _, m := range s.Memberships {
		if s.AddressID == "" || m.AddressID == s.AddressID {
			return m, true
		}
	}
	return Membership{}, false
}

// ListSharedFolders lists the folders other accounts share with this one and whose invitation it accepted.
func ListSharedFolders(ctx context.Context, auth Auth) ([]SharedLink, error) {
	var out []SharedLink
	anchor := ""
	for {
		var res struct {
			Links    []SharedLink
			AnchorID string
			More     flag
		}
		path := "/drive/v2/sharedwithme"
		if anchor != "" {
			path += "?AnchorID=" + url.QueryEscape(anchor)
		}
		if err := do(ctx, auth, "GET", path, nil, &res); err != nil {
			return nil, err
		}
		for _, link := range res.Links {
			if link.ShareTargetType == shareTargetFolder {
				out = append(out, link)
			}
		}
		if !res.More {
			return out, nil
		}
		// A list cut short would make the sync take the rest for withdrawn.
		if res.AnchorID == "" || res.AnchorID == anchor {
			return nil, errors.New("shared with me: the server announced another page but not where it starts")
		}
		anchor = res.AnchorID
	}
}

// GetShare returns share `shareID` with this account's memberships.
func GetShare(ctx context.Context, auth Auth, shareID string) (Share, error) {
	var share Share
	if err := do(ctx, auth, "GET", "/drive/shares/"+shareID, nil, &share); err != nil {
		return Share{}, err
	}
	return share, nil
}
