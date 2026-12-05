//go:build windows

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"github.com/go-ole/go-ole"
	"github.com/go-ole/go-ole/oleutil"
	"golang.org/x/sys/windows"
)

var (
	procWindowFromPoint  = user32.NewProc("WindowFromPoint")
	procGetAncestor      = user32.NewProc("GetAncestor")
	procGetClassName     = user32.NewProc("GetClassNameW")
	procGetSystemMetrics = user32.NewProc("GetSystemMetrics")
	procEnumChildWindows = user32.NewProc("EnumChildWindows")
	procGetWindowText    = user32.NewProc("GetWindowTextW")
	procGetParent        = user32.NewProc("GetParent")
)

const (
	gaRoot            = 2
	smCxScreen        = 0
	smCyScreen        = 1
	smXVirtualScreen  = 76
	smYVirtualScreen  = 77
	smCxVirtualScreen = 78
	smCyVirtualScreen = 79
)

func metric(i int) int {
	r, _, _ := procGetSystemMetrics.Call(uintptr(i))
	return int(int32(r))
}

func className(h uintptr) string {
	buf := make([]uint16, 256)
	n, _, _ := procGetClassName.Call(h, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return windows.UTF16ToString(buf[:n])
}

func windowText(h uintptr) string {
	buf := make([]uint16, 1024)
	n, _, _ := procGetWindowText.Call(h, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return windows.UTF16ToString(buf[:n])
}

func desktopDir() (string, error) {
	return windows.KnownFolderPath(windows.FOLDERID_Desktop, 0)
}

// platformDropTarget finds the folder under the drop point: the desktop,
// or the folder an Explorer window shows. Anything else (an app window)
// falls back to the desktop with a note.
func platformDropTarget(mode string, x, y float64, path string, virtual bool) (string, string, error) {
	if serviceChild {
		return dropTargetAsUser(mode, x, y, path, virtual)
	}
	switch mode {
	case "path":
		d, err := cleanTargetDir(path)
		return d, "", err
	case "desktop":
		d, err := desktopDir()
		return d, "", err
	}
	desk, err := desktopDir()
	if err != nil {
		return "", "", err
	}
	// The picture is the primary monitor (ddagrab) or the virtual desktop
	// (gdigrab); both in this process's own (DPI-virtualised) coordinates,
	// which is what WindowFromPoint expects too.
	var px, py int
	if virtual {
		px = metric(smXVirtualScreen) + int(x*float64(metric(smCxVirtualScreen)))
		py = metric(smYVirtualScreen) + int(y*float64(metric(smCyVirtualScreen)))
	} else {
		px = int(x * float64(metric(smCxScreen)))
		py = int(y * float64(metric(smCyScreen)))
	}
	pt := uintptr(uint32(int32(px))) | uintptr(uint32(int32(py)))<<32
	h, _, _ := procWindowFromPoint.Call(pt)
	if h == 0 {
		return desk, "", nil
	}
	root, _, _ := procGetAncestor.Call(h, gaRoot)
	switch className(root) {
	case "Progman", "WorkerW":
		return desk, "", nil
	case "CabinetWClass", "ExploreWClass":
		if p := explorerFolder(root); p != "" {
			return p, "", nil
		}
		return desk, "没认出这个文件夹窗口的位置，已放到桌面", nil
	}
	return desk, "松手的地方不是桌面或文件夹窗口，已放到桌面", nil
}

// explorerFolder returns the file-system folder an Explorer window shows.
func explorerFolder(hwnd uintptr) string {
	if p := shellWindowPath(hwnd); usableDir(p) {
		return p
	}
	if p := addressBarPath(hwnd); usableDir(p) {
		return p
	}
	return ""
}

func usableDir(p string) bool {
	if p == "" || !filepath.IsAbs(p) {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// shellWindowPath asks the shell (Shell.Application.Windows()) which folder
// the window with this handle shows. Runs on its own COM thread.
func shellWindowPath(hwnd uintptr) string {
	out := make(chan string, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		out <- shellWindowPathCOM(hwnd)
	}()
	return <-out
}

func shellWindowPathCOM(hwnd uintptr) (path string) {
	defer func() {
		if recover() != nil {
			path = ""
		}
	}()
	if err := ole.CoInitializeEx(0, ole.COINIT_APARTMENTTHREADED); err != nil {
		var oe *ole.OleError
		if !errors.As(err, &oe) || oe.Code() != 1 { // S_FALSE: already initialised
			return ""
		}
	}
	defer ole.CoUninitialize()
	unk, err := oleutil.CreateObject("Shell.Application")
	if err != nil {
		return ""
	}
	defer unk.Release()
	shell, err := unk.QueryInterface(ole.IID_IDispatch)
	if err != nil {
		return ""
	}
	defer shell.Release()
	wv, err := oleutil.CallMethod(shell, "Windows")
	if err != nil {
		return ""
	}
	wins := wv.ToIDispatch()
	defer wins.Release()
	cv, err := oleutil.GetProperty(wins, "Count")
	if err != nil {
		return ""
	}
	n := int(cv.Val)
	for i := 0; i < n; i++ {
		iv, err := oleutil.CallMethod(wins, "Item", i)
		if err != nil || iv.VT != ole.VT_DISPATCH {
			continue
		}
		item := iv.ToIDispatch()
		hv, err := oleutil.GetProperty(item, "HWND")
		if err != nil || uintptr(hv.Val) != hwnd {
			item.Release()
			continue
		}
		p := ""
		if dv, err := oleutil.GetProperty(item, "Document"); err == nil && dv.VT == ole.VT_DISPATCH {
			doc := dv.ToIDispatch()
			if fv, err := oleutil.GetProperty(doc, "Folder"); err == nil && fv.VT == ole.VT_DISPATCH {
				folder := fv.ToIDispatch()
				if sv, err := oleutil.GetProperty(folder, "Self"); err == nil && sv.VT == ole.VT_DISPATCH {
					self := sv.ToIDispatch()
					if pv, err := oleutil.GetProperty(self, "Path"); err == nil {
						p = pv.ToString()
					}
					self.Release()
				}
				folder.Release()
			}
			doc.Release()
		}
		item.Release()
		return p
	}
	return ""
}

// addressBarPath reads the Explorer address bar ("地址: D:\游戏") as a
// fallback when the shell does not list the window (elevated callers).
func addressBarPath(hwnd uintptr) string {
	var found string
	cb := syscall.NewCallback(func(h, _ uintptr) uintptr {
		if className(h) != "ToolbarWindow32" {
			return 1
		}
		parent, _, _ := procGetParent.Call(h)
		if className(parent) != "Breadcrumb Parent" {
			return 1
		}
		t := windowText(h)
		if i := strings.Index(t, ": "); i >= 0 {
			found = strings.TrimSpace(t[i+2:])
		} else if i := strings.Index(t, "："); i >= 0 {
			found = strings.TrimSpace(t[i+len("："):])
		}
		return 0
	})
	procEnumChildWindows.Call(hwnd, cb, 0)
	return found
}
