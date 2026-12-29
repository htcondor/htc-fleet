//go:build !darwin

package setup

const (
	// localDir is where the installer puts the program. SELinux policies
	// label files below /opt/*/bin as programs (bin_t), which systemd starts
	// as unconfined_service_t. It leaves a library (lib_t), as below
	// /usr/local/lib, in init_t, which may reach neither Docker nor the
	// network.
	localDir = localHome + "/bin"
	// localHome holds localDir, and nothing else.
	localHome = "/opt/htc-zygote"
)
