package workspace

import (
	"cmp"
	"slices"
)

// room is what a stop's save may hold, and every candidate for it with the bytes it
// takes, in the order they are kept: the open chat, then the working files, then the
// other chats, then Git's history.
type room struct {
	// limit is all a save may hold, and floor what the workspace takes without its
	// files and its history.
	limit, floor int64
	// open is the open chat, and history Git's history; 0 when there is none.
	open, history int64
	// files are the working files, largest first.
	files []int64
	// others are the other chats in the order they are saved.
	others []int64
}

// roomPlan is what a save keeps. Nothing is given room that the plan leaves out.
type roomPlan struct {
	open, history bool
	// leftOut is how many of the largest files are left out.
	leftOut int
}

// plan decides once what is kept. An item is left out only for one before it that
// would not fit otherwise: the open chat only when it doesn't fit at all, the
// largest files only for the open chat or for the rest of the files, and the history
// for the files, or when that lets one more of the other chats in.
func (r room) plan() roomPlan {
	var p roomPlan
	left := r.limit - r.floor
	if r.open > 0 && r.open <= left {
		p.open, left = true, left-r.open
	}
	files := int64(0)
	for _, size := range r.files {
		files += size
	}
	for files > left && p.leftOut < len(r.files) {
		files -= r.files[p.leftOut]
		p.leftOut++
	}
	left -= files
	p.history = r.history <= left && fitting(r.others, left-r.history) == fitting(r.others, left)
	return p
}

// fitting is how many of the chats are saved in room, each in turn while it fits, as
// the chats are chosen.
func fitting(chats []int64, room int64) int {
	n := 0
	for _, size := range chats {
		if size <= room {
			room, n = room-size, n+1
		}
	}
	return n
}

// largestFirst is the working files by the room they take, largest first.
func largestFirst(files []workingFile) []workingFile {
	bySize := slices.Clone(files)
	slices.SortStableFunc(bySize, func(a, b workingFile) int { return cmp.Compare(fileRoom(b), fileRoom(a)) })
	return bySize
}

// fileRoom is what a working file takes on restore, with its row in Git's index.
func fileRoom(f workingFile) int64 { return f.Size + fileIndexRow + int64(len(f.Path)) + trackedRow }

// emptyHistory is room for the one empty commit that replaces a history left out.
const emptyHistory = 64 << 10
