package engine

import (
	"fmt"
	"strings"

	"github.com/gregor-tokarev/fam/internal/transport"
)

// The user can keep a file that FAM changes in another place, for example in a dotfiles repository,
// with a link to it in the home folder. FAM then writes the file that the link leads to, and the link
// stays. When that is not clearly safe, FAM changes nothing.

// linkOpts returns what a check of the file p needs to know about a link.
func (e *Env) linkOpts(p string) transport.ReadOpts {
	if strings.HasPrefix(p, strings.TrimSuffix(e.Facts.Home, "/")+"/") {
		return transport.ReadOpts{Home: e.Facts.Home}
	}
	return transport.ReadOpts{} // a system file
}

// deadLink returns a conflict when p is a link that does not lead to a regular file.
func deadLink(p string, fi transport.FileInfo) error {
	var why string
	switch fi.Leads {
	case "", "file":
		return nil
	case "missing":
		why = "leads to a file that does not exist, or that FAM cannot see. Restore that file, or remove the link"
	case "unreadable":
		why = "leads to a file that FAM cannot read. Allow reads of it, or replace the link with a file"
	case "dir":
		why = "leads to a folder. FAM needs a file. Remove the link, or point it to a file"
	case "loop":
		why = "leads back to itself. Remove the link, or point it to a file"
	default:
		why = "does not lead to a regular file. Remove the link, or point it to a file"
	}
	return conflict(fmt.Sprintf("%s is a link to %s, and it %s", p, fi.Target, why))
}

// lockedLink returns a conflict when p is a link to a file that FAM must not or cannot change.
func lockedLink(p string, fi transport.FileInfo) error {
	var why string
	switch {
	case fi.Outside:
		why = "that file is not in the home folder, so other users or programs can depend on it. Move it into the home folder, or replace the link with a file"
	case fi.Blocked == "file":
		why = "FAM cannot write that file. Allow writes to it, or replace the link with a file"
	case fi.Blocked == "dir":
		why = "FAM cannot write in the folder of that file. Allow writes to the folder, or replace the link with a file"
	case fi.Blocked != "":
		why = "that file belongs to another user or group, which FAM cannot keep. Change its owner, or replace the link with a file"
	default:
		return nil
	}
	return conflict(fmt.Sprintf("%s is a link to %s. FAM must change that file, but %s", p, fi.Real, why))
}

// inLink tells in a plan which file FAM changes for a link.
func inLink(fi transport.FileInfo) string {
	if fi.Type != "link" {
		return ""
	}
	return " in " + fi.Real + " (this path is a link to it, and stays a link)"
}
