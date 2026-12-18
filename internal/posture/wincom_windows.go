//go:build windows

package posture

import (
	"context"
	"errors"
	"math"
	"reflect"
	"runtime"
	"time"

	"github.com/go-ole/go-ole"
	"github.com/go-ole/go-ole/oleutil"
	"github.com/yusufpapurcu/wmi"
)

// A missing property leaves its field zero (or nil) instead of failing the row.
var winWMIClient = &wmi.Client{AllowMissingFields: true, NonePtrZero: true, PtrNil: true}

const (
	winCIMV2        = `root\CIMV2`
	winSecurityCtr  = `root\SecurityCenter2`
	winDefenderNS   = `root\Microsoft\Windows\Defender`
	winFirewallNS   = `root\StandardCimv2`
	winBitLockerNS  = `root\CIMV2\Security\MicrosoftVolumeEncryption`
	winStorageNS    = `root\Microsoft\Windows\Storage`
	winWMINamespace = `root\WMI`
)

// winQuery runs a WQL query in a namespace, giving up after CommandTimeout. A
// query it gives up on keeps running in the background (WMI can't be
// cancelled) and fills only its own rows, never the caller's.
func winQuery[T any](ctx context.Context, namespace, query string) ([]T, error) {
	ctx, cancel := context.WithTimeout(ctx, CommandTimeout)
	defer cancel()
	type result struct {
		rows []T
		err  error
	}
	done := make(chan result, 1)
	go func() {
		var rows []T
		err := winWMIClient.Query(query, &rows, nil, namespace)
		var mismatch *wmi.ErrFieldMismatch
		if errors.As(err, &mismatch) {
			err = nil
		}
		done <- result{rows, err}
	}()
	select {
	case r := <-done:
		return r.rows, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// winCOM runs fn on an OS thread of its own with COM initialised, giving up
// after timeout. fn returns its result rather than writing the caller's
// variables, so one given up on can finish later without a race.
func winCOM[T any](ctx context.Context, timeout time.Duration, fn func() (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	type result struct {
		v   T
		err error
	}
	done := make(chan result, 1)
	go func() {
		// The thread is never unlocked: it ends with the goroutine, taking its
		// COM apartment with it instead of handing it to other goroutines.
		runtime.LockOSThread()
		if err := ole.CoInitializeEx(0, ole.COINIT_MULTITHREADED); err != nil {
			var oe *ole.OleError
			if !errors.As(err, &oe) || oe.Code() != 1 { // S_FALSE: already initialised
				var zero T
				done <- result{zero, err}
				return
			}
		}
		defer ole.CoUninitialize()
		v, err := fn()
		done <- result{v, err}
	}()
	select {
	case r := <-done:
		return r.v, r.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

func winCreate(progID string) (*ole.IDispatch, error) {
	unknown, err := oleutil.CreateObject(progID)
	if err != nil {
		return nil, err
	}
	defer unknown.Release()
	return unknown.QueryInterface(ole.IID_IDispatch)
}

// winDispatch reads a property that holds an object. The caller clears the
// variant, which releases the object.
func winDispatch(d *ole.IDispatch, name string, params ...any) (*ole.IDispatch, *ole.VARIANT, error) {
	v, err := oleutil.GetProperty(d, name, params...)
	if err != nil {
		return nil, nil, err
	}
	obj := v.ToIDispatch()
	if obj == nil {
		v.Clear()
		return nil, nil, errors.New("posture: " + name + " is not an object")
	}
	return obj, v, nil
}

func winString(d *ole.IDispatch, name string, params ...any) string {
	v, err := oleutil.GetProperty(d, name, params...)
	if err != nil {
		return ""
	}
	defer v.Clear()
	return v.ToString()
}

func winInt(d *ole.IDispatch, name string, params ...any) (int64, bool) {
	v, err := oleutil.GetProperty(d, name, params...)
	if err != nil {
		return 0, false
	}
	defer v.Clear()
	val := v.Value()
	if b, ok := val.(bool); ok {
		if b {
			return 1, true
		}
		return 0, true
	}
	if val == nil {
		return 0, false
	}
	rv := reflect.ValueOf(val)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int(), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return int64(rv.Uint()), true
	}
	return 0, false
}

func winBool(d *ole.IDispatch, name string, params ...any) (bool, bool) {
	n, ok := winInt(d, name, params...)
	return n != 0, ok
}

// winDate reads a VT_DATE property. go-ole's own conversion splits the double
// over two integer registers on arm64, where VariantTimeToSystemTime reads it
// from a float register.
func winDate(d *ole.IDispatch, name string) (time.Time, bool) {
	v, err := oleutil.GetProperty(d, name)
	if err != nil {
		return time.Time{}, false
	}
	defer v.Clear()
	if v.VT != ole.VT_DATE {
		return time.Time{}, false
	}
	return winOLEDate(math.Float64frombits(uint64(v.Val)))
}

// winStrings reads a collection of strings (Count and Item(i)).
func winStrings(d *ole.IDispatch, name string) []string {
	coll, v, err := winDispatch(d, name)
	if err != nil {
		return nil
	}
	defer v.Clear()
	n, _ := winInt(coll, "Count")
	out := make([]string, 0, n)
	for i := int64(0); i < n; i++ {
		if s := winString(coll, "Item", int32(i)); s != "" {
			out = append(out, s)
		}
	}
	return out
}
