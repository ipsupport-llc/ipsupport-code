// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build trinix

// Package unix on trinix: the system's interface as package syscall
// has it (GOOS=trinix in the Go tree), with the names and helpers the
// rest of package unix offers on other systems.

package unix

import (
	"syscall"
	"time"
	"unsafe"
)

type (
	Errno         = syscall.Errno
	Signal        = syscall.Signal
	Termios       = syscall.Termios
	Winsize       = syscall.Winsize
	Stat_t        = syscall.Stat_t
	Timespec      = syscall.Timespec
	Timeval       = syscall.Timeval
	Rlimit        = syscall.Rlimit
	Rusage        = syscall.Rusage
	WaitStatus    = syscall.WaitStatus
	Sockaddr      = syscall.Sockaddr
	SockaddrInet4 = syscall.SockaddrInet4
	SockaddrInet6 = syscall.SockaddrInet6
	SockaddrUnix  = syscall.SockaddrUnix
	Iovec         = syscall.Iovec
	Linger        = syscall.Linger
	Flock_t       = syscall.Flock_t
	Utsname       = syscall.Utsname
)

const (
	O_RDONLY              = syscall.O_RDONLY
	O_WRONLY              = syscall.O_WRONLY
	O_RDWR                = syscall.O_RDWR
	O_CREAT               = syscall.O_CREAT
	O_TRUNC               = syscall.O_TRUNC
	O_APPEND              = syscall.O_APPEND
	O_EXCL                = syscall.O_EXCL
	O_NOCTTY              = syscall.O_NOCTTY
	O_NONBLOCK            = syscall.O_NONBLOCK
	O_DIRECTORY           = syscall.O_DIRECTORY
	O_DIRECT              = syscall.O_DIRECT
	O_NOFOLLOW            = syscall.O_NOFOLLOW
	O_CLOEXEC             = syscall.O_CLOEXEC
	AT_FDCWD              = syscall.AT_FDCWD
	AT_SYMLINK_NOFOLLOW   = syscall.AT_SYMLINK_NOFOLLOW
	AT_REMOVEDIR          = syscall.AT_REMOVEDIR
	AT_SYMLINK_FOLLOW     = syscall.AT_SYMLINK_FOLLOW
	AT_EACCESS            = syscall.AT_EACCESS
	F_DUPFD               = syscall.F_DUPFD
	F_GETFD               = syscall.F_GETFD
	F_SETFD               = syscall.F_SETFD
	F_GETFL               = syscall.F_GETFL
	F_SETFL               = syscall.F_SETFL
	FD_CLOEXEC            = syscall.FD_CLOEXEC
	F_GETLK               = syscall.F_GETLK
	F_SETLK               = syscall.F_SETLK
	F_SETLKW              = syscall.F_SETLKW
	F_CLOSEM              = syscall.F_CLOSEM
	F_RDLCK               = syscall.F_RDLCK
	F_WRLCK               = syscall.F_WRLCK
	F_UNLCK               = syscall.F_UNLCK
	SEEK_SET              = syscall.SEEK_SET
	SEEK_CUR              = syscall.SEEK_CUR
	SEEK_END              = syscall.SEEK_END
	POSIX_FADV_NORMAL     = syscall.POSIX_FADV_NORMAL
	POSIX_FADV_RANDOM     = syscall.POSIX_FADV_RANDOM
	POSIX_FADV_SEQUENTIAL = syscall.POSIX_FADV_SEQUENTIAL
	POSIX_FADV_WILLNEED   = syscall.POSIX_FADV_WILLNEED
	POSIX_FADV_DONTNEED   = syscall.POSIX_FADV_DONTNEED
	POSIX_FADV_NOREUSE    = syscall.POSIX_FADV_NOREUSE
	SA_NOCLDSTOP          = syscall.SA_NOCLDSTOP
	SA_SIGINFO            = syscall.SA_SIGINFO
	SA_RESTART            = syscall.SA_RESTART
	SA_RESETHAND          = syscall.SA_RESETHAND
	SA_NODEFER            = syscall.SA_NODEFER
	SA_ONSTACK            = syscall.SA_ONSTACK
	SS_ONSTACK            = syscall.SS_ONSTACK
	SS_DISABLE            = syscall.SS_DISABLE
	SI_USER               = syscall.SI_USER
	SI_TKILL              = syscall.SI_TKILL
	SI_QUEUE              = syscall.SI_QUEUE
	SI_TIMER              = syscall.SI_TIMER
	SI_MESGQ              = syscall.SI_MESGQ
	SI_ASYNCIO            = syscall.SI_ASYNCIO
	SI_KERNEL             = syscall.SI_KERNEL
	ILL_ILLOPC            = syscall.ILL_ILLOPC
	ILL_ILLOPN            = syscall.ILL_ILLOPN
	ILL_ILLADR            = syscall.ILL_ILLADR
	ILL_ILLTRP            = syscall.ILL_ILLTRP
	ILL_PRVOPC            = syscall.ILL_PRVOPC
	ILL_PRVREG            = syscall.ILL_PRVREG
	ILL_COPROC            = syscall.ILL_COPROC
	ILL_BADSTK            = syscall.ILL_BADSTK
	FPE_INTDIV            = syscall.FPE_INTDIV
	FPE_INTOVF            = syscall.FPE_INTOVF
	FPE_FLTDIV            = syscall.FPE_FLTDIV
	FPE_FLTOVF            = syscall.FPE_FLTOVF
	FPE_FLTUND            = syscall.FPE_FLTUND
	FPE_FLTRES            = syscall.FPE_FLTRES
	FPE_FLTINV            = syscall.FPE_FLTINV
	FPE_FLTSUB            = syscall.FPE_FLTSUB
	SEGV_MAPERR           = syscall.SEGV_MAPERR
	SEGV_ACCERR           = syscall.SEGV_ACCERR
	BUS_ADRALN            = syscall.BUS_ADRALN
	BUS_ADRERR            = syscall.BUS_ADRERR
	BUS_OBJERR            = syscall.BUS_OBJERR
	TRAP_BRKPT            = syscall.TRAP_BRKPT
	TRAP_TRACE            = syscall.TRAP_TRACE
	CLD_EXITED            = syscall.CLD_EXITED
	CLD_KILLED            = syscall.CLD_KILLED
	CLD_DUMPED            = syscall.CLD_DUMPED
	CLD_TRAPPED           = syscall.CLD_TRAPPED
	CLD_STOPPED           = syscall.CLD_STOPPED
	CLD_CONTINUED         = syscall.CLD_CONTINUED
	POLL_IN               = syscall.POLL_IN
	POLL_OUT              = syscall.POLL_OUT
	POLL_MSG              = syscall.POLL_MSG
	POLL_ERR              = syscall.POLL_ERR
	POLL_PRI              = syscall.POLL_PRI
	POLL_HUP              = syscall.POLL_HUP
	AF_UNSPEC             = syscall.AF_UNSPEC
	AF_UNIX               = syscall.AF_UNIX
	AF_INET               = syscall.AF_INET
	AF_INET6              = syscall.AF_INET6
	SOCK_STREAM           = syscall.SOCK_STREAM
	SOCK_DGRAM            = syscall.SOCK_DGRAM
	SOCK_RAW              = syscall.SOCK_RAW
	SOCK_NONBLOCK         = syscall.SOCK_NONBLOCK
	SOCK_CLOEXEC          = syscall.SOCK_CLOEXEC
	SOL_SOCKET            = syscall.SOL_SOCKET
	SO_REUSEADDR          = syscall.SO_REUSEADDR
	SO_TYPE               = syscall.SO_TYPE
	SO_ERROR              = syscall.SO_ERROR
	SO_BROADCAST          = syscall.SO_BROADCAST
	SO_SNDBUF             = syscall.SO_SNDBUF
	SO_RCVBUF             = syscall.SO_RCVBUF
	SO_KEEPALIVE          = syscall.SO_KEEPALIVE
	SO_LINGER             = syscall.SO_LINGER
	SO_PEERCRED           = syscall.SO_PEERCRED
	SO_RCVTIMEO           = syscall.SO_RCVTIMEO
	SO_SNDTIMEO           = syscall.SO_SNDTIMEO
	SO_ACCEPTCONN         = syscall.SO_ACCEPTCONN
	MSG_PEEK              = syscall.MSG_PEEK
	MSG_TRUNC             = syscall.MSG_TRUNC
	MSG_DONTWAIT          = syscall.MSG_DONTWAIT
	MSG_NOSIGNAL          = syscall.MSG_NOSIGNAL
	SHUT_RD               = syscall.SHUT_RD
	SHUT_WR               = syscall.SHUT_WR
	SHUT_RDWR             = syscall.SHUT_RDWR
	SOMAXCONN             = syscall.SOMAXCONN
	IN_CLASSA_NET         = syscall.IN_CLASSA_NET
	IN_CLASSB_NET         = syscall.IN_CLASSB_NET
	IN_CLASSC_NET         = syscall.IN_CLASSC_NET
	IPPROTO_IP            = syscall.IPPROTO_IP
	IPPROTO_ICMP          = syscall.IPPROTO_ICMP
	IPPROTO_TCP           = syscall.IPPROTO_TCP
	IPPROTO_UDP           = syscall.IPPROTO_UDP
	IPPROTO_IPV6          = syscall.IPPROTO_IPV6
	IPPROTO_RAW           = syscall.IPPROTO_RAW
	IPPROTO_ICMPV6        = syscall.IPPROTO_ICMPV6
	IPV6_UNICAST_HOPS     = syscall.IPV6_UNICAST_HOPS
	IPV6_V6ONLY           = syscall.IPV6_V6ONLY
	IP_TOS                = syscall.IP_TOS
	IP_TTL                = syscall.IP_TTL
	IPPORT_RESERVED       = syscall.IPPORT_RESERVED
	INET_ADDRSTRLEN       = syscall.INET_ADDRSTRLEN
	INET6_ADDRSTRLEN      = syscall.INET6_ADDRSTRLEN
	TCP_NODELAY           = syscall.TCP_NODELAY
	TCP_MAXSEG            = syscall.TCP_MAXSEG
	TCP_KEEPIDLE          = syscall.TCP_KEEPIDLE
	TCP_KEEPINTVL         = syscall.TCP_KEEPINTVL
	TCP_KEEPCNT           = syscall.TCP_KEEPCNT
	T_DIR                 = syscall.T_DIR
	T_FILE                = syscall.T_FILE
	T_DEV                 = syscall.T_DEV
	T_FIFO                = syscall.T_FIFO
	T_SYMLINK             = syscall.T_SYMLINK
	S_IFMT                = syscall.S_IFMT
	S_IFSOCK              = syscall.S_IFSOCK
	S_IFLNK               = syscall.S_IFLNK
	S_IFREG               = syscall.S_IFREG
	S_IFBLK               = syscall.S_IFBLK
	S_IFDIR               = syscall.S_IFDIR
	S_IFCHR               = syscall.S_IFCHR
	S_IFIFO               = syscall.S_IFIFO
	S_ISUID               = syscall.S_ISUID
	S_ISGID               = syscall.S_ISGID
	S_ISVTX               = syscall.S_ISVTX
	S_IRWXU               = syscall.S_IRWXU
	S_IRUSR               = syscall.S_IRUSR
	S_IWUSR               = syscall.S_IWUSR
	S_IXUSR               = syscall.S_IXUSR
	S_IRWXG               = syscall.S_IRWXG
	S_IRGRP               = syscall.S_IRGRP
	S_IWGRP               = syscall.S_IWGRP
	S_IXGRP               = syscall.S_IXGRP
	S_IRWXO               = syscall.S_IRWXO
	S_IROTH               = syscall.S_IROTH
	S_IWOTH               = syscall.S_IWOTH
	S_IXOTH               = syscall.S_IXOTH
	UTIME_NOW             = syscall.UTIME_NOW
	UTIME_OMIT            = syscall.UTIME_OMIT
	WNOHANG               = syscall.WNOHANG
	WUNTRACED             = syscall.WUNTRACED
	WCONTINUED            = syscall.WCONTINUED
	PROT_NONE             = syscall.PROT_NONE
	PROT_READ             = syscall.PROT_READ
	PROT_WRITE            = syscall.PROT_WRITE
	PROT_EXEC             = syscall.PROT_EXEC
	MAP_SHARED            = syscall.MAP_SHARED
	MAP_PRIVATE           = syscall.MAP_PRIVATE
	MAP_FIXED             = syscall.MAP_FIXED
	MAP_ANONYMOUS         = syscall.MAP_ANONYMOUS
	MAP_POPULATE          = syscall.MAP_POPULATE
	MS_ASYNC              = syscall.MS_ASYNC
	MS_INVALIDATE         = syscall.MS_INVALIDATE
	MS_SYNC               = syscall.MS_SYNC
	MADV_NORMAL           = syscall.MADV_NORMAL
	MADV_RANDOM           = syscall.MADV_RANDOM
	MADV_SEQUENTIAL       = syscall.MADV_SEQUENTIAL
	MADV_WILLNEED         = syscall.MADV_WILLNEED
	MADV_DONTNEED         = syscall.MADV_DONTNEED
	NCCS                  = syscall.NCCS
	VINTR                 = syscall.VINTR
	VQUIT                 = syscall.VQUIT
	VERASE                = syscall.VERASE
	VKILL                 = syscall.VKILL
	VEOF                  = syscall.VEOF
	VTIME                 = syscall.VTIME
	VMIN                  = syscall.VMIN
	VSWTC                 = syscall.VSWTC
	VSTART                = syscall.VSTART
	VSTOP                 = syscall.VSTOP
	VSUSP                 = syscall.VSUSP
	VEOL                  = syscall.VEOL
	VREPRINT              = syscall.VREPRINT
	VDISCARD              = syscall.VDISCARD
	VWERASE               = syscall.VWERASE
	VLNEXT                = syscall.VLNEXT
	VEOL2                 = syscall.VEOL2
	IGNBRK                = syscall.IGNBRK
	BRKINT                = syscall.BRKINT
	IGNPAR                = syscall.IGNPAR
	PARMRK                = syscall.PARMRK
	INPCK                 = syscall.INPCK
	ISTRIP                = syscall.ISTRIP
	INLCR                 = syscall.INLCR
	IGNCR                 = syscall.IGNCR
	ICRNL                 = syscall.ICRNL
	IUCLC                 = syscall.IUCLC
	IXON                  = syscall.IXON
	IXANY                 = syscall.IXANY
	IXOFF                 = syscall.IXOFF
	IMAXBEL               = syscall.IMAXBEL
	IUTF8                 = syscall.IUTF8
	OPOST                 = syscall.OPOST
	OLCUC                 = syscall.OLCUC
	ONLCR                 = syscall.ONLCR
	OCRNL                 = syscall.OCRNL
	ONOCR                 = syscall.ONOCR
	ONLRET                = syscall.ONLRET
	OFILL                 = syscall.OFILL
	OFDEL                 = syscall.OFDEL
	NLDLY                 = syscall.NLDLY
	CRDLY                 = syscall.CRDLY
	TABDLY                = syscall.TABDLY
	TAB0                  = syscall.TAB0
	TAB3                  = syscall.TAB3
	XTABS                 = syscall.XTABS
	BSDLY                 = syscall.BSDLY
	VTDLY                 = syscall.VTDLY
	FFDLY                 = syscall.FFDLY
	CBAUD                 = syscall.CBAUD
	B0                    = syscall.B0
	B50                   = syscall.B50
	B75                   = syscall.B75
	B110                  = syscall.B110
	B134                  = syscall.B134
	B150                  = syscall.B150
	B200                  = syscall.B200
	B300                  = syscall.B300
	B600                  = syscall.B600
	B1200                 = syscall.B1200
	B1800                 = syscall.B1800
	B2400                 = syscall.B2400
	B4800                 = syscall.B4800
	B9600                 = syscall.B9600
	B19200                = syscall.B19200
	B38400                = syscall.B38400
	CSIZE                 = syscall.CSIZE
	CS5                   = syscall.CS5
	CS6                   = syscall.CS6
	CS7                   = syscall.CS7
	CS8                   = syscall.CS8
	CSTOPB                = syscall.CSTOPB
	CREAD                 = syscall.CREAD
	PARENB                = syscall.PARENB
	PARODD                = syscall.PARODD
	HUPCL                 = syscall.HUPCL
	CLOCAL                = syscall.CLOCAL
	ISIG                  = syscall.ISIG
	ICANON                = syscall.ICANON
	XCASE                 = syscall.XCASE
	ECHO                  = syscall.ECHO
	ECHOE                 = syscall.ECHOE
	ECHOK                 = syscall.ECHOK
	ECHONL                = syscall.ECHONL
	NOFLSH                = syscall.NOFLSH
	TOSTOP                = syscall.TOSTOP
	ECHOCTL               = syscall.ECHOCTL
	ECHOPRT               = syscall.ECHOPRT
	ECHOKE                = syscall.ECHOKE
	FLUSHO                = syscall.FLUSHO
	PENDIN                = syscall.PENDIN
	IEXTEN                = syscall.IEXTEN
	TCSANOW               = syscall.TCSANOW
	TCSADRAIN             = syscall.TCSADRAIN
	TCSAFLUSH             = syscall.TCSAFLUSH
	TCIFLUSH              = syscall.TCIFLUSH
	TCOFLUSH              = syscall.TCOFLUSH
	TCIOFLUSH             = syscall.TCIOFLUSH
	TCOOFF                = syscall.TCOOFF
	TCOON                 = syscall.TCOON
	TCIOFF                = syscall.TCIOFF
	TCION                 = syscall.TCION
	IOCPARM_SHIFT         = syscall.IOCPARM_SHIFT
	IOC_VOID              = syscall.IOC_VOID
	IOC_OUT               = syscall.IOC_OUT
	IOC_IN                = syscall.IOC_IN
	TCGETS                = syscall.TCGETS
	TCSETS                = syscall.TCSETS
	TCSETSW               = syscall.TCSETSW
	TCSETSF               = syscall.TCSETSF
	TIOCSCTTY             = syscall.TIOCSCTTY
	TIOCGPGRP             = syscall.TIOCGPGRP
	TIOCSPGRP             = syscall.TIOCSPGRP
	TIOCGWINSZ            = syscall.TIOCGWINSZ
	BLKRRPART             = syscall.BLKRRPART
	TIOCSWINSZ            = syscall.TIOCSWINSZ
	FIONREAD              = syscall.FIONREAD
	TIOCNOTTY             = syscall.TIOCNOTTY
	FIONBIO               = syscall.FIONBIO
	TIOCGPTN              = syscall.TIOCGPTN
	TIOCSCHARS            = syscall.TIOCSCHARS
	POLLIN                = syscall.POLLIN
	POLLPRI               = syscall.POLLPRI
	POLLOUT               = syscall.POLLOUT
	POLLERR               = syscall.POLLERR
	POLLHUP               = syscall.POLLHUP
	POLLNVAL              = syscall.POLLNVAL
	STDIN_FILENO          = syscall.STDIN_FILENO
	STDOUT_FILENO         = syscall.STDOUT_FILENO
	STDERR_FILENO         = syscall.STDERR_FILENO
	F_OK                  = syscall.F_OK
	R_OK                  = syscall.R_OK
	W_OK                  = syscall.W_OK
	X_OK                  = syscall.X_OK
	PRIO_PROCESS          = syscall.PRIO_PROCESS
	PRIO_PGRP             = syscall.PRIO_PGRP
	PRIO_USER             = syscall.PRIO_USER
	RLIMIT_CPU            = syscall.RLIMIT_CPU
	RLIMIT_FSIZE          = syscall.RLIMIT_FSIZE
	RLIMIT_DATA           = syscall.RLIMIT_DATA
	RLIMIT_STACK          = syscall.RLIMIT_STACK
	RLIMIT_CORE           = syscall.RLIMIT_CORE
	RLIMIT_NPROC          = syscall.RLIMIT_NPROC
	RLIMIT_NOFILE         = syscall.RLIMIT_NOFILE
	RLIMIT_AS             = syscall.RLIMIT_AS
	RLIM_NLIMITS          = syscall.RLIM_NLIMITS
	RUSAGE_SELF           = syscall.RUSAGE_SELF
	RUSAGE_CHILDREN       = syscall.RUSAGE_CHILDREN
	IFNAMSIZ              = syscall.IFNAMSIZ
	IFF_UP                = syscall.IFF_UP
	IFF_BROADCAST         = syscall.IFF_BROADCAST
	IFF_POINTOPOINT       = syscall.IFF_POINTOPOINT
	IFF_LOOPBACK          = syscall.IFF_LOOPBACK
	IFF_RUNNING           = syscall.IFF_RUNNING
	SIOCGIFNAME           = syscall.SIOCGIFNAME
	SIOCGIFFLAGS          = syscall.SIOCGIFFLAGS
	SIOCSIFFLAGS          = syscall.SIOCSIFFLAGS
	SIOCGIFADDR           = syscall.SIOCGIFADDR
	SIOCSIFADDR           = syscall.SIOCSIFADDR
	SIOCGIFNETMASK        = syscall.SIOCGIFNETMASK
	SIOCSIFNETMASK        = syscall.SIOCSIFNETMASK
	SIOCGIFMTU            = syscall.SIOCGIFMTU
	SIOCGIFHWADDR         = syscall.SIOCGIFHWADDR
	SIOCGIFINDEX          = syscall.SIOCGIFINDEX
	SIOCGIFSTATS          = syscall.SIOCGIFSTATS
	SIOCSRTGW             = syscall.SIOCSRTGW
	SIOCGRTGW             = syscall.SIOCGRTGW
	SIOCGSOCKTAB          = syscall.SIOCGSOCKTAB
	SIOCDHCP              = syscall.SIOCDHCP
	SIOCADDRT             = syscall.SIOCADDRT
	SIOCDELRT             = syscall.SIOCDELRT
	SIOCGRTAB             = syscall.SIOCGRTAB
	SIOCGIPSTATS          = syscall.SIOCGIPSTATS
	SIOCDHCPD             = syscall.SIOCDHCPD
	SIOCSIFADDR6          = syscall.SIOCSIFADDR6
	SIOCGIFADDR6          = syscall.SIOCGIFADDR6
	SIOCDIFADDR6          = syscall.SIOCDIFADDR6
	SIOCADDRT6            = syscall.SIOCADDRT6
	SIOCDELRT6            = syscall.SIOCDELRT6
	SIOCGRTAB6            = syscall.SIOCGRTAB6
	SIOCGSOCKTAB6         = syscall.SIOCGSOCKTAB6
	SIOCGRA6              = syscall.SIOCGRA6
	RTF_CONNECTED         = syscall.RTF_CONNECTED
	RTF_STATIC            = syscall.RTF_STATIC
	RTF_DEFAULT           = syscall.RTF_DEFAULT
	LOCK_SH               = syscall.LOCK_SH
	LOCK_EX               = syscall.LOCK_EX
	LOCK_NB               = syscall.LOCK_NB
	LOCK_UN               = syscall.LOCK_UN
	EDEADLK               = syscall.EDEADLK
	ENOLCK                = syscall.ENOLCK
	EPERM                 = syscall.EPERM
	ENOENT                = syscall.ENOENT
	ESRCH                 = syscall.ESRCH
	EINTR                 = syscall.EINTR
	EIO                   = syscall.EIO
	E2BIG                 = syscall.E2BIG
	ENOEXEC               = syscall.ENOEXEC
	EBADF                 = syscall.EBADF
	ECHILD                = syscall.ECHILD
	EAGAIN                = syscall.EAGAIN
	ENOMEM                = syscall.ENOMEM
	EACCES                = syscall.EACCES
	EFAULT                = syscall.EFAULT
	ENOTBLK               = syscall.ENOTBLK
	EEXIST                = syscall.EEXIST
	EXDEV                 = syscall.EXDEV
	ENOTDIR               = syscall.ENOTDIR
	ENOTTY                = syscall.ENOTTY
	ETXTBSY               = syscall.ETXTBSY
	EFBIG                 = syscall.EFBIG
	EROFS                 = syscall.EROFS
	EMLINK                = syscall.EMLINK
	EDOM                  = syscall.EDOM
	ELOOP                 = syscall.ELOOP
	ENOTSUP               = syscall.ENOTSUP
	EOPNOTSUPP            = syscall.EOPNOTSUPP
	EOVERFLOW             = syscall.EOVERFLOW
	EILSEQ                = syscall.EILSEQ
	ENXIO                 = syscall.ENXIO
	EBUSY                 = syscall.EBUSY
	ENODEV                = syscall.ENODEV
	ETIMEDOUT             = syscall.ETIMEDOUT
	EISDIR                = syscall.EISDIR
	EINVAL                = syscall.EINVAL
	ENFILE                = syscall.ENFILE
	EMFILE                = syscall.EMFILE
	ENOSPC                = syscall.ENOSPC
	ESPIPE                = syscall.ESPIPE
	EPIPE                 = syscall.EPIPE
	ERANGE                = syscall.ERANGE
	ENAMETOOLONG          = syscall.ENAMETOOLONG
	ENOSYS                = syscall.ENOSYS
	ENOTEMPTY             = syscall.ENOTEMPTY
	ENOTSOCK              = syscall.ENOTSOCK
	EDESTADDRREQ          = syscall.EDESTADDRREQ
	EMSGSIZE              = syscall.EMSGSIZE
	EPROTOTYPE            = syscall.EPROTOTYPE
	ENOPROTOOPT           = syscall.ENOPROTOOPT
	EPROTONOSUPPORT       = syscall.EPROTONOSUPPORT
	EAFNOSUPPORT          = syscall.EAFNOSUPPORT
	EADDRINUSE            = syscall.EADDRINUSE
	EADDRNOTAVAIL         = syscall.EADDRNOTAVAIL
	ENETDOWN              = syscall.ENETDOWN
	ENETUNREACH           = syscall.ENETUNREACH
	ECONNABORTED          = syscall.ECONNABORTED
	ECONNRESET            = syscall.ECONNRESET
	ENOBUFS               = syscall.ENOBUFS
	EISCONN               = syscall.EISCONN
	ENOTCONN              = syscall.ENOTCONN
	ECONNREFUSED          = syscall.ECONNREFUSED
	EHOSTUNREACH          = syscall.EHOSTUNREACH
	EALREADY              = syscall.EALREADY
	EINPROGRESS           = syscall.EINPROGRESS
	EUCLEAN               = syscall.EUCLEAN
	ECANCELED             = syscall.ECANCELED
	SIGHUP                = syscall.SIGHUP
	SIGINT                = syscall.SIGINT
	SIGQUIT               = syscall.SIGQUIT
	SIGILL                = syscall.SIGILL
	SIGTRAP               = syscall.SIGTRAP
	SIGBUS                = syscall.SIGBUS
	SIGSYS                = syscall.SIGSYS
	SIGTTIN               = syscall.SIGTTIN
	SIGTTOU               = syscall.SIGTTOU
	SIGURG                = syscall.SIGURG
	SIGXCPU               = syscall.SIGXCPU
	SIGXFSZ               = syscall.SIGXFSZ
	SIGVTALRM             = syscall.SIGVTALRM
	SIGPROF               = syscall.SIGPROF
	SIGPOLL               = syscall.SIGPOLL
	SIGPWR                = syscall.SIGPWR
	SIGABRT               = syscall.SIGABRT
	SIGFPE                = syscall.SIGFPE
	SIGKILL               = syscall.SIGKILL
	SIGUSR1               = syscall.SIGUSR1
	SIGSEGV               = syscall.SIGSEGV
	SIGUSR2               = syscall.SIGUSR2
	SIGPIPE               = syscall.SIGPIPE
	SIGALRM               = syscall.SIGALRM
	SIGTERM               = syscall.SIGTERM
	SIGCHLD               = syscall.SIGCHLD
	SIGCONT               = syscall.SIGCONT
	SIGSTOP               = syscall.SIGSTOP
	SIGTSTP               = syscall.SIGTSTP
	SIGWINCH              = syscall.SIGWINCH
	SYS_EXIT              = syscall.SYS_EXIT
	SYS_FORK              = syscall.SYS_FORK
	SYS_READ              = syscall.SYS_READ
	SYS_WRITE             = syscall.SYS_WRITE
	SYS_OPEN              = syscall.SYS_OPEN
	SYS_CLOSE             = syscall.SYS_CLOSE
	SYS_EXECVE            = syscall.SYS_EXECVE
	SYS_GETPID            = syscall.SYS_GETPID
	SYS_DUP               = syscall.SYS_DUP
	SYS_PIPE              = syscall.SYS_PIPE
	SYS_CHDIR             = syscall.SYS_CHDIR
	SYS_MKDIR             = syscall.SYS_MKDIR
	SYS_UNLINK            = syscall.SYS_UNLINK
	SYS_FSTAT             = syscall.SYS_FSTAT
	SYS_KILL              = syscall.SYS_KILL
	SYS_LSEEK             = syscall.SYS_LSEEK
	SYS_GETCWD            = syscall.SYS_GETCWD
	SYS_SETPGID           = syscall.SYS_SETPGID
	SYS_TCSETPGRP         = syscall.SYS_TCSETPGRP
	SYS_DUP2              = syscall.SYS_DUP2
	SYS_GETPPID           = syscall.SYS_GETPPID
	SYS_RENAME            = syscall.SYS_RENAME
	SYS_IOCTL             = syscall.SYS_IOCTL
	SYS_LINK              = syscall.SYS_LINK
	SYS_SYMLINK           = syscall.SYS_SYMLINK
	SYS_READLINK          = syscall.SYS_READLINK
	SYS_LSTAT             = syscall.SYS_LSTAT
	SYS_POLL              = syscall.SYS_POLL
	SYS_GETUID            = syscall.SYS_GETUID
	SYS_GETEUID           = syscall.SYS_GETEUID
	SYS_GETGID            = syscall.SYS_GETGID
	SYS_GETEGID           = syscall.SYS_GETEGID
	SYS_SETUID            = syscall.SYS_SETUID
	SYS_SETGID            = syscall.SYS_SETGID
	SYS_CHMOD             = syscall.SYS_CHMOD
	SYS_CHOWN             = syscall.SYS_CHOWN
	SYS_UMASK             = syscall.SYS_UMASK
	SYS_ACCESS            = syscall.SYS_ACCESS
	SYS_FTRUNCATE         = syscall.SYS_FTRUNCATE
	SYS_TRUNCATE          = syscall.SYS_TRUNCATE
	SYS_UTIME             = syscall.SYS_UTIME
	SYS_FUTIMENS          = syscall.SYS_FUTIMENS
	SYS_FCHMOD            = syscall.SYS_FCHMOD
	SYS_GETPGID           = syscall.SYS_GETPGID
	SYS_SOCKETCALL        = syscall.SYS_SOCKETCALL
	SYS_FCNTL             = syscall.SYS_FCNTL
	SYS_SETSID            = syscall.SYS_SETSID
	SYS_GETSID            = syscall.SYS_GETSID
	SYS_SETRESUID         = syscall.SYS_SETRESUID
	SYS_SETRESGID         = syscall.SYS_SETRESGID
	SYS_GETTID            = syscall.SYS_GETTID
	SYS_RLIMIT            = syscall.SYS_RLIMIT
	SYS_CHROOT            = syscall.SYS_CHROOT
	SYS_MKNOD             = syscall.SYS_MKNOD
	SYS_FLOCK             = syscall.SYS_FLOCK
	SYS_FSYNC             = syscall.SYS_FSYNC
	SYS_WAITPID           = syscall.SYS_WAITPID
	SYS_MMAP              = syscall.SYS_MMAP
	SYS_MUNMAP            = syscall.SYS_MUNMAP
	SYS_MPROTECT          = syscall.SYS_MPROTECT
	SYS_SCHED_YIELD       = syscall.SYS_SCHED_YIELD
	SYS_STAT              = syscall.SYS_STAT
	SYS_GETREALTIME       = syscall.SYS_GETREALTIME
	SYS_TKILL             = syscall.SYS_TKILL
	SYS_FCHOWN            = syscall.SYS_FCHOWN
	SYS_KQUEUE            = syscall.SYS_KQUEUE
	SYS_KEVENT            = syscall.SYS_KEVENT
	SYS_PREAD             = syscall.SYS_PREAD
	SYS_PWRITE            = syscall.SYS_PWRITE
	SYS_CLOCK_GET         = syscall.SYS_CLOCK_GET
	SCM_RIGHTS            = syscall.SCM_RIGHTS
	RLIM_INFINITY         = syscall.RLIM_INFINITY
	EWOULDBLOCK           = syscall.EWOULDBLOCK
	AF_LOCAL              = syscall.AF_LOCAL
	MAP_ANON              = syscall.MAP_ANON
	SYS_GETPRIORITY       = syscall.SYS_GETPRIORITY
	SYS_SETPRIORITY       = syscall.SYS_SETPRIORITY
)

const FD_SETSIZE = 0x400

// FdSet is a select set of FD_SETSIZE bits (fdset.go's methods).
type FdSet struct {
	Bits [16]int64
}

const NFDBITS = 0x40

func Syscall(trap, a1, a2, a3 uintptr) (r1, r2 uintptr, err Errno) {
	return syscall.Syscall(trap, a1, a2, a3)
}
func Syscall6(trap, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err Errno) {
	return syscall.Syscall6(trap, a1, a2, a3, a4, a5, a6)
}
func RawSyscall(trap, a1, a2, a3 uintptr) (r1, r2 uintptr, err Errno) {
	return syscall.RawSyscall(trap, a1, a2, a3)
}
func RawSyscall6(trap, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err Errno) {
	return syscall.RawSyscall6(trap, a1, a2, a3, a4, a5, a6)
}

func errnoErr(e Errno) error {
	if e == 0 {
		return nil
	}
	return e
}

var (
	Open                = syscall.Open
	Read                = syscall.Read
	Write               = syscall.Write
	Close               = syscall.Close
	Seek                = syscall.Seek
	Pread               = syscall.Pread
	Pwrite              = syscall.Pwrite
	Dup                 = syscall.Dup
	Dup2                = syscall.Dup2
	Pipe                = syscall.Pipe
	Pipe2               = syscall.Pipe2
	Getpid              = syscall.Getpid
	Getppid             = syscall.Getppid
	Getuid              = syscall.Getuid
	Geteuid             = syscall.Geteuid
	Getgid              = syscall.Getgid
	Getegid             = syscall.Getegid
	Getpgid             = syscall.Getpgid
	Getpgrp             = syscall.Getpgrp
	Setpgid             = syscall.Setpgid
	Setsid              = syscall.Setsid
	Kill                = syscall.Kill
	Stat                = syscall.Stat
	Lstat               = syscall.Lstat
	Fstat               = syscall.Fstat
	Mkdir               = syscall.Mkdir
	Unlink              = syscall.Unlink
	Rmdir               = syscall.Rmdir
	Rename              = syscall.Rename
	Link                = syscall.Link
	Symlink             = syscall.Symlink
	Readlink            = syscall.Readlink
	Chdir               = syscall.Chdir
	Chmod               = syscall.Chmod
	Chown               = syscall.Chown
	Fchmod              = syscall.Fchmod
	Fchown              = syscall.Fchown
	Ftruncate           = syscall.Ftruncate
	Truncate            = syscall.Truncate
	Fsync               = syscall.Fsync
	Getwd               = syscall.Getwd
	Getcwd              = syscall.Getcwd
	Umask               = syscall.Umask
	Exit                = syscall.Exit
	Access              = syscall.Access
	Flock               = syscall.Flock
	SetNonblock         = syscall.SetNonblock
	CloseOnExec         = syscall.CloseOnExec
	Socket              = syscall.Socket
	Bind                = syscall.Bind
	Connect             = syscall.Connect
	Listen              = syscall.Listen
	Accept              = syscall.Accept
	Shutdown            = syscall.Shutdown
	Getsockname         = syscall.Getsockname
	Getpeername         = syscall.Getpeername
	GetsockoptInt       = syscall.GetsockoptInt
	SetsockoptInt       = syscall.SetsockoptInt
	Getrlimit           = syscall.Getrlimit
	Setrlimit           = syscall.Setrlimit
	Getrusage           = syscall.Getrusage
	Wait4               = syscall.Wait4
	Gettimeofday        = syscall.Gettimeofday
	Getpagesize         = syscall.Getpagesize
	Environ             = syscall.Environ
	Getenv              = syscall.Getenv
	Setenv              = syscall.Setenv
	Unsetenv            = syscall.Unsetenv
	Clearenv            = syscall.Clearenv
	ByteSliceFromString = syscall.ByteSliceFromString
	BytePtrFromString   = syscall.BytePtrFromString
	Mmap                = syscall.Mmap
	Munmap              = syscall.Munmap
	FcntlFlock          = syscall.FcntlFlock
	Tcgetpgrp           = syscall.Tcgetpgrp
	Tcsetpgrp           = syscall.Tcsetpgrp
)

func Socketpair(domain, typ, proto int) (fd [2]int, err error) {
	f, err := syscall.Socketpair(domain, typ, proto)
	return f, err
}

func Gettid() int { return syscall.Gettid() }

// Faccessat: a relative path from dirfd is not on trinix's access.
func Faccessat(dirfd int, path string, mode uint32, flags int) error {
	if dirfd != AT_FDCWD && (len(path) == 0 || path[0] != '/') {
		return ENOSYS
	}
	if flags != 0 {
		return ENOTSUP
	}
	return syscall.Access(path, mode)
}

func FcntlInt(fd uintptr, cmd, arg int) (int, error) {
	r, _, e := syscall.Syscall(syscall.SYS_FCNTL, fd, uintptr(cmd), uintptr(arg))
	if e != 0 {
		return -1, e
	}
	return int(r), nil
}

func ioctlPtr(fd int, req uint, arg unsafe.Pointer) error {
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(req), uintptr(arg))
	return errnoErr(e)
}

func IoctlGetTermios(fd int, req uint) (*Termios, error) {
	var t Termios
	err := ioctlPtr(fd, req, unsafe.Pointer(&t))
	return &t, err
}

func IoctlSetTermios(fd int, req uint, t *Termios) error {
	return ioctlPtr(fd, req, unsafe.Pointer(t))
}

func IoctlGetWinsize(fd int, req uint) (*Winsize, error) {
	var w Winsize
	err := ioctlPtr(fd, req, unsafe.Pointer(&w))
	return &w, err
}

func IoctlSetWinsize(fd int, req uint, w *Winsize) error {
	return ioctlPtr(fd, req, unsafe.Pointer(w))
}

// IoctlGetInt and IoctlSetInt: trinix's ioctls pass words.
func IoctlGetInt(fd int, req uint) (int, error) {
	var v int64
	err := ioctlPtr(fd, req, unsafe.Pointer(&v))
	return int(v), err
}

func IoctlSetInt(fd int, req uint, value int) error {
	v := int64(value)
	return ioctlPtr(fd, req, unsafe.Pointer(&v))
}

func IoctlSetPointerInt(fd int, req uint, value int) error { return IoctlSetInt(fd, req, value) }

// PollFd is what Go programs for other systems expect; the kernel's struct
// pollfd is three longs, so Poll hands it those.
type PollFd struct {
	Fd      int32
	Events  int16
	Revents int16
}

func Poll(fds []PollFd, timeout int) (n int, err error) {
	var few [8][3]int
	k := few[:0]
	for _, f := range fds {
		k = append(k, [3]int{int(f.Fd), int(f.Events), 0})
	}
	var p unsafe.Pointer
	if len(k) > 0 {
		p = unsafe.Pointer(&k[0])
	}
	r, _, e := syscall.Syscall(SYS_POLL, uintptr(p), uintptr(len(k)), uintptr(timeout))
	if e != 0 {
		return -1, e
	}
	for i := range fds {
		fds[i].Revents = int16(k[i][2])
	}
	return int(r), nil
}

func Uname(u *Utsname) error {
	*u = Utsname{}
	put := func(dst []int8, s string) {
		for i := 0; i < len(s) && i < len(dst)-1; i++ {
			dst[i] = int8(s[i])
		}
	}
	put(u.Sysname[:], "trinix")
	h, _ := syscall.Getenv("HOSTNAME")
	if h == "" {
		h = "trinix"
	}
	put(u.Nodename[:], h)
	put(u.Machine[:], machine)
	return nil
}

func TimespecToNsec(ts Timespec) int64 { return ts.Sec*1e9 + ts.Nsec }
func NsecToTimespec(nsec int64) Timespec {
	sec, nsec := nsec/1e9, nsec%1e9
	if nsec < 0 {
		sec, nsec = sec-1, nsec+1e9
	}
	return Timespec{Sec: sec, Nsec: nsec}
}
func TimeToTimespec(t time.Time) (Timespec, error) {
	return Timespec{Sec: t.Unix(), Nsec: int64(t.Nanosecond())}, nil
}
func TimevalToNsec(tv Timeval) int64 { return tv.Sec*1e9 + tv.Usec*1e3 }
func NsecToTimeval(nsec int64) Timeval {
	ts := NsecToTimespec(nsec + 999) // up to the next microsecond
	return Timeval{Sec: ts.Sec, Usec: ts.Nsec / 1e3}
}

func Major(dev uint64) uint32          { return uint32(dev >> 8 & 0xfff) }
func Minor(dev uint64) uint32          { return uint32(dev & 0xff) }
func Mkdev(major, minor uint32) uint64 { return uint64(major)<<8 | uint64(minor) }

func SignalName(s syscall.Signal) string { return s.String() }
func ErrnoName(e syscall.Errno) string   { return e.Error() }

// Select: trinix has poll, not select; the sets become a pollfd array.
func Select(nfd int, r *FdSet, w *FdSet, e *FdSet, timeout *Timeval) (n int, err error) {
	if nfd < 0 || nfd > FD_SETSIZE {
		return -1, EINVAL
	}
	sets := [3]struct {
		set       *FdSet
		ask, tell int16 // what is asked of poll, and what of its answer counts
	}{
		{r, POLLIN, POLLIN | POLLHUP | POLLERR},
		{w, POLLOUT, POLLOUT | POLLERR},
		{e, POLLPRI, POLLPRI},
	}
	var fds []PollFd
	for fd := 0; fd < nfd; fd++ {
		var ev int16
		for _, s := range sets {
			if s.set != nil && s.set.IsSet(fd) {
				ev |= s.ask
			}
		}
		if ev != 0 {
			fds = append(fds, PollFd{Fd: int32(fd), Events: ev})
		}
	}
	ms := -1
	if timeout != nil {
		ms = int(timeout.Sec*1000 + (timeout.Usec+999)/1000)
	}
	if _, err = Poll(fds, ms); err != nil {
		return -1, err
	}
	for _, p := range fds {
		if p.Revents&POLLNVAL != 0 {
			return -1, EBADF
		}
	}
	for _, s := range sets {
		if s.set != nil {
			s.set.Zero()
		}
	}
	for _, p := range fds {
		for _, s := range sets {
			if p.Events&s.ask != 0 && p.Revents&s.tell != 0 {
				s.set.Set(int(p.Fd))
				n++
			}
		}
	}
	return n, nil
}

// Extended attributes: trinix keeps none.

func Listxattr(path string, dest []byte) (sz int, err error)             { return 0, ENOTSUP }
func Getxattr(path string, attr string, dest []byte) (sz int, err error) { return 0, ENOTSUP }
func Setxattr(path string, attr string, data []byte, flags int) error    { return ENOTSUP }
