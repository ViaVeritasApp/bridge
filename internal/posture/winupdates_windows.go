//go:build windows

package posture

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/go-ole/go-ole"
	"github.com/go-ole/go-ole/oleutil"
	"golang.org/x/sys/windows/registry"
)

// winSearching is set while a Windows Update search runs, including one given
// up on: a second search never starts beside a stuck one.
var winSearching atomic.Bool

func updates(ctx context.Context) (*Updates, error) {
	if !winSearching.CompareAndSwap(false, true) {
		return nil, errors.New("posture: the last Windows Update search hasn't finished")
	}
	type found struct {
		rows   []winUpdateRow
		reboot bool
		last   *time.Time
	}
	f, err := winCOM(ctx, CommandTimeout*3, func() (found, error) {
		defer winSearching.Store(false)
		rows, err := winSearchUpdates()
		if err != nil {
			return found{}, err
		}
		reboot, last := winUpdateAgentState()
		return found{rows, reboot, last}, nil
	})
	if err != nil {
		// A search given up on clears the flag itself once it ends.
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			winSearching.Store(false)
		}
		return nil, fmt.Errorf("posture: windows update search: %w", err)
	}
	return winUpdates(f.rows, f.reboot || winRebootPending(), f.last), nil
}

// winSearchUpdates asks the Windows Update Agent what is waiting, from what its
// last scan stored: Online false keeps it from reaching the update service.
func winSearchUpdates() ([]winUpdateRow, error) {
	session, err := winCreate("Microsoft.Update.Session")
	if err != nil {
		return nil, err
	}
	defer session.Release()
	sv, err := oleutil.CallMethod(session, "CreateUpdateSearcher")
	if err != nil {
		return nil, err
	}
	defer sv.Clear()
	searcher := sv.ToIDispatch()
	if _, err := oleutil.PutProperty(searcher, "Online", false); err != nil {
		return nil, err
	}
	rv, err := oleutil.CallMethod(searcher, "Search", "IsInstalled=0 and IsHidden=0")
	if err != nil {
		return nil, err
	}
	defer rv.Clear()
	result := rv.ToIDispatch()
	// OperationResultCode: 2 succeeded, 3 succeeded with errors.
	if code, ok := winInt(result, "ResultCode"); ok && code != 2 && code != 3 {
		return nil, fmt.Errorf("search ended with result code %d", code)
	}
	list, lv, err := winDispatch(result, "Updates")
	if err != nil {
		return nil, err
	}
	defer lv.Clear()
	count, _ := winInt(list, "Count")
	rows := make([]winUpdateRow, 0, min(count, MaxPending+1))
	for i := int64(0); i < count && len(rows) <= MaxPending; i++ {
		item, iv, err := winDispatch(list, "Item", int32(i))
		if err != nil {
			continue
		}
		rows = append(rows, winUpdateItem(item))
		iv.Clear()
	}
	return rows, nil
}

func winUpdateItem(item *ole.IDispatch) winUpdateRow {
	row := winUpdateRow{
		Title:        winString(item, "Title"),
		MsrcSeverity: winString(item, "MsrcSeverity"),
		KBs:          winStrings(item, "KBArticleIDs"),
	}
	cats, cv, err := winDispatch(item, "Categories")
	if err != nil {
		return row
	}
	defer cv.Clear()
	n, _ := winInt(cats, "Count")
	for j := int64(0); j < n; j++ {
		cat, v, err := winDispatch(cats, "Item", int32(j))
		if err != nil {
			continue
		}
		row.CategoryIDs = append(row.CategoryIDs, winString(cat, "CategoryID"))
		row.CategoryNames = append(row.CategoryNames, winString(cat, "Name"))
		v.Clear()
	}
	return row
}

// winUpdateAgentState is whether the agent waits for a restart and when its
// last search succeeded. Either may be unknown.
func winUpdateAgentState() (reboot bool, last *time.Time) {
	if info, err := winCreate("Microsoft.Update.SystemInfo"); err == nil {
		reboot, _ = winBool(info, "RebootRequired")
		info.Release()
	}
	if auto, err := winCreate("Microsoft.Update.AutoUpdate"); err == nil {
		if results, v, err := winDispatch(auto, "Results"); err == nil {
			if t, ok := winDate(results, "LastSearchSuccessDate"); ok {
				last = &t
			}
			v.Clear()
		}
		auto.Release()
	}
	return reboot, last
}

// winRebootPending is whether Windows Update or servicing left a restart to do.
func winRebootPending() bool {
	for _, path := range []string{
		`SOFTWARE\Microsoft\Windows\CurrentVersion\WindowsUpdate\Auto Update\RebootRequired`,
		`SOFTWARE\Microsoft\Windows\CurrentVersion\Component Based Servicing\RebootPending`,
	} {
		if k, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE|registry.WOW64_64KEY); err == nil {
			k.Close()
			return true
		}
	}
	return false
}
