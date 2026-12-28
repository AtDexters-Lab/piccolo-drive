package small

import (
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// quietly keeps a program out of the way: it has no window, and works when
// nobody else needs the processor.
func quietly(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW | windows.IDLE_PRIORITY_CLASS}
}

// job holds the programs that end with us, whatever happens to us, and that get
// no more memory than this.
var job = sync.OnceValues(func() (windows.Handle, error) {
	j, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	var x windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	x.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_PROCESS_MEMORY
	x.ProcessMemoryLimit = 2 << 30
	_, err = windows.SetInformationJobObject(j, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&x)), uint32(unsafe.Sizeof(x)))
	return j, err
})

func start(cmd *exec.Cmd) error {
	j, err := job()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	p, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err == nil {
		err = windows.AssignProcessToJobObject(j, p)
		windows.CloseHandle(p)
	}
	if err != nil && cmd.Process.Kill() == nil { // it has ended already if that fails
		cmd.Wait()
		return err
	}
	return nil
}
