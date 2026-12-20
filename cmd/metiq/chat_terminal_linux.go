package main

import "golang.org/x/sys/unix"

const chatGetTermios = unix.TCGETS
const chatSetTermios = unix.TCSETS
