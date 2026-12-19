package main

import "golang.org/x/sys/unix"

const chatGetTermios = unix.TIOCGETA
const chatSetTermios = unix.TIOCSETA
