package install

import "golang.org/x/sys/unix"

// termios 请求号因系统而异；恢复时使用即时写入，不丢弃用户输入。
const getTermios, setTermios = unix.TIOCGETA, unix.TIOCSETA
