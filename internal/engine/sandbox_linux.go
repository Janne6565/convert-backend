package engine

import "github.com/landlock-lsm/go-landlock/landlock"

// restrict limits this process to reading the system and the source, and writing to its work
// directory. A document that includes /data/convert.db or another person's upload gets nothing.
// There is no fallback: a kernel without Landlock must not run untrusted files unnoticed.
func restrict(source, workDir string) error {
	return landlock.V3.RestrictPaths(
		landlock.RODirs("/usr", "/etc", "/proc", "/sys").IgnoreIfMissing(),
		landlock.RODirs("/bin", "/sbin", "/lib", "/lib64", "/opt", "/var/lib", "/var/cache").IgnoreIfMissing(),
		landlock.RWFiles("/dev/null", "/dev/zero", "/dev/random", "/dev/urandom").IgnoreIfMissing(),
		landlock.ROFiles(source),
		landlock.RWDirs(workDir),
		// LibreOffice insists on /tmp for its sockets, whatever TMPDIR says.
		landlock.RWDirs("/tmp"),
	)
}
