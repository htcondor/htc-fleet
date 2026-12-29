package setup

const (
	// localDir is where the package puts the program, and only root can
	// change it. Homebrew gives directories below /usr/local to a user.
	localDir  = "/opt/htc-zygote"
	localHome = localDir
)
