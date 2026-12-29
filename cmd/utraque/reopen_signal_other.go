//go:build !darwin

package main

import "syscall"

// reopenSignal is SIGHUP, the logrotate convention: these platforms do not all
// have the safer SIGINFO that darwin uses.
const reopenSignal = syscall.SIGHUP
