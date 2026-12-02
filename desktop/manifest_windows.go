//go:build windows

package desktop

import (
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

const commonControlsManifest = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
  <assemblyIdentity type="win32" name="RemoteMCP.Desktop" version="1.0.0.0" processorArchitecture="*"/>
  <dependency>
    <dependentAssembly>
      <assemblyIdentity type="win32" name="Microsoft.Windows.Common-Controls" version="6.0.0.0" processorArchitecture="*" publicKeyToken="6595b64144ccf1df" language="*"/>
    </dependentAssembly>
  </dependency>
</assembly>
`

type activationContext struct {
	size     uint32
	flags    uint32
	source   *uint16
	cpu      uint16
	language uint16
	dir      *uint16
	resource *uint16
	program  *uint16
	module   uintptr
}

// Configure Common Controls on the locked UI thread without requiring an
// external manifest or resource compiler in the user's Go installation.
func activateCommonControls() (func(), error) {
	file, err := os.CreateTemp("", "remote-mcp-*.manifest")
	if err != nil {
		return nil, err
	}
	path := file.Name()
	defer os.Remove(path)
	_, writeErr := file.WriteString(commonControlsManifest)
	closeErr := file.Close()
	if writeErr != nil {
		return nil, writeErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	source, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	kernel := syscall.NewLazyDLL("kernel32.dll")
	create := kernel.NewProc("CreateActCtxW")
	activate := kernel.NewProc("ActivateActCtx")
	deactivate := kernel.NewProc("DeactivateActCtx")
	release := kernel.NewProc("ReleaseActCtx")
	activation := activationContext{source: source}
	activation.size = uint32(unsafe.Sizeof(activation))
	handle, _, callErr := create.Call(uintptr(unsafe.Pointer(&activation)))
	runtime.KeepAlive(source)
	if handle == ^uintptr(0) {
		return nil, fmt.Errorf("初始化 Windows 通用控件失败: %w", callErr)
	}
	var cookie uintptr
	if ok, _, callErr := activate.Call(handle, uintptr(unsafe.Pointer(&cookie))); ok == 0 {
		release.Call(handle)
		return nil, fmt.Errorf("激活 Windows 通用控件失败: %w", callErr)
	}
	return func() {
		deactivate.Call(0, cookie)
		release.Call(handle)
	}, nil
}
