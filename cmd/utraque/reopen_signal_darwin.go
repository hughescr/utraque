package main

import "syscall"

// reopenSignal is SIGINFO and not the usual SIGHUP because a crash leaves our
// pid in the pid file, and an unrelated process may have that pid by the time
// newsyslog signals it. SIGINFO is ignored by default; SIGHUP would kill it.
const reopenSignal = syscall.SIGINFO
