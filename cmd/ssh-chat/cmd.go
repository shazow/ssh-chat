package main

import (
	"bufio"
	"fmt"
	"io/ioutil"
	"net/http"
	"os"
	"os/signal"
	"os/user"
	"strings"
	"time"

	"github.com/alexcesaro/log"
	"github.com/alexcesaro/log/golog"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	flags "github.com/jessevdk/go-flags"
	"golang.org/x/crypto/ssh"
	"golang.org/x/net/netutil"

	sshchat "github.com/shazow/ssh-chat"
	"github.com/shazow/ssh-chat/apron"
	"github.com/shazow/ssh-chat/chat"
	"github.com/shazow/ssh-chat/chat/message"
	"github.com/shazow/ssh-chat/sshd"

	_ "net/http/pprof"
)

// Version of the binary, assigned during build.
var Version string = "dev"

// Options contains the flag options
type Options struct {
	Admin      string   `long:"admin" description:"File of public keys who are admins."`
	Bind       string   `long:"bind" description:"Host and port to listen on." default:"0.0.0.0:2022"`
	Identity   []string `short:"i" long:"identity" description:"Private key to identify server with." default:"~/.ssh/id_rsa"`
	Log        string   `long:"log" description:"Write chat log to this file."`
	Motd       string   `long:"motd" description:"Optional Message of the Day file."`
	Pprof      int      `long:"pprof" description:"Enable pprof http server for profiling."`
	Verbose    []bool   `short:"v" long:"verbose" description:"Show verbose logging."`
	Version    bool     `long:"version" description:"Print version and exit."`
	Allowlist  string   `long:"allowlist" description:"Optional file of public keys who are allowed to connect."`
	Whitelist  string   `long:"whitelist" dexcription:"Old name for allowlist option"`
	Passphrase string   `long:"unsafe-passphrase" description:"Require an interactive passphrase to connect. Allowlist feature is more secure."`

	ApronBind string   `long:"apron-bind" description:"Host and port, or domain with AutoTLS, to serve apron.chat clients on, such as :8080 or ssh.chat. Any origin may connect. Must face clients directly, not a proxy: limits are by address."`
	ApronLink []string `long:"apron-link" description:"apron.chat server to share the room with, such as wss://apron.example/ws. Append #N for a new invite."`

	RequirePubkey bool `long:"require-pubkey" description:"Refuse connections that do not present a public key, so every user has a key fingerprint. Any key is accepted. Has no effect with --unsafe-passphrase."`
}

const extraHelp = `There are hidden options and easter eggs in ssh-chat. The source code is a good
place to start looking. Some useful links:

* Project Repository:
  https://github.com/shazow/ssh-chat
* Project Wiki FAQ:
  https://github.com/shazow/ssh-chat/wiki/FAQ
`

var logLevels = []log.Level{
	log.Warning,
	log.Info,
	log.Debug,
}

func fail(code int, format string, args ...interface{}) {
	fmt.Fprintf(os.Stderr, format, args...)
	os.Exit(code)
}

func main() {
	options := Options{}
	parser := flags.NewParser(&options, flags.Default)
	p, err := parser.Parse()
	if err != nil {
		if p == nil {
			fmt.Print(err)
		}
		if flagErr, ok := err.(*flags.Error); ok && flagErr.Type == flags.ErrHelp {
			fmt.Print(extraHelp)
		}
		return
	}

	if options.Pprof != 0 {
		go func() {
			fmt.Println(http.ListenAndServe(fmt.Sprintf("localhost:%d", options.Pprof), nil))
		}()
	}

	if options.Version {
		fmt.Println(Version)
		return
	}
	if len(options.ApronLink) > 0 && options.ApronBind == "" {
		fail(2, "--apron-link requires --apron-bind\n")
	}

	// Figure out the log level
	numVerbose := len(options.Verbose)
	if numVerbose >= len(logLevels) {
		numVerbose = len(logLevels) - 1
	}

	logLevel := logLevels[numVerbose]
	logger := golog.New(os.Stderr, logLevel)
	sshchat.SetLogger(logger)

	if logLevel == log.Debug {
		// Enable logging from submodules
		chat.SetLogger(os.Stderr)
		sshd.SetLogger(os.Stderr)
		message.SetLogger(os.Stderr)
	}

	auth := sshchat.NewAuth()
	config := sshd.MakeAuth(auth)
	config.ServerVersion = "SSH-2.0-Go ssh-chat"
	// FIXME: Should we be using config.NoClientAuth = true by default?

	// The first identity, which Apron user_ids and link invites derive from.
	var hostKey ssh.PublicKey
	var hostKeyPath string
	for _, privateKeyPath := range options.Identity {
		if strings.HasPrefix(privateKeyPath, "~/") {
			user, err := user.Current()
			if err == nil {
				privateKeyPath = strings.Replace(privateKeyPath, "~", user.HomeDir, 1)
			}
		}

		signer, err := ReadPrivateKey(privateKeyPath)
		if err != nil {
			fail(3, "Failed to read identity private key: %v\n", err)
		}

		if hostKey == nil {
			hostKey, hostKeyPath = signer.PublicKey(), privateKeyPath
		}
		config.AddHostKey(signer)
		fmt.Printf("Added server identity: %s\n", sshd.Fingerprint(signer.PublicKey()))
	}

	s, err := sshd.ListenSSH(options.Bind, config)
	if err != nil {
		fail(4, "Failed to listen on socket: %v\n", err)
	}
	defer s.Close()
	s.RateLimit = sshd.NewInputLimiter

	fmt.Printf("Listening for connections on %v\n", s.Addr().String())

	host := sshchat.NewHost(s, auth)
	host.SetTheme(message.Themes[0])
	host.Version = Version

	if options.Passphrase != "" {
		auth.SetPassphrase(options.Passphrase)
	}
	auth.SetRequirePubkey(options.RequirePubkey)

	err = auth.LoadOps(loaderFromFile(options.Admin, logger))
	if err != nil {
		fail(5, "Failed to load admins: %v\n", err)
	}

	if options.Allowlist == "" && options.Whitelist != "" {
		fmt.Println("--whitelist was renamed to --allowlist.")
		options.Allowlist = options.Whitelist
	}
	err = auth.LoadAllowlist(loaderFromFile(options.Allowlist, logger))
	if err != nil {
		fail(6, "Failed to load allowlist: %v\n", err)
	}
	auth.SetAllowlistMode(options.Allowlist != "")

	if options.Motd != "" {
		host.GetMOTD = func() (string, error) {
			motd, err := ioutil.ReadFile(options.Motd)
			if err != nil {
				return "", err
			}
			motdString := string(motd)
			// hack to normalize line endings into \r\n
			motdString = strings.Replace(motdString, "\r\n", "\n", -1)
			motdString = strings.Replace(motdString, "\n", "\r\n", -1)
			return motdString, nil
		}
		if motdString, err := host.GetMOTD(); err != nil {
			fail(7, "Failed to load MOTD file: %v\n", err)
		} else {
			host.SetMotd(motdString)
		}
	}

	if options.Log == "-" {
		host.SetLogging(os.Stdout)
	} else if options.Log != "" {
		fp, err := os.OpenFile(options.Log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
		if err != nil {
			fail(8, "Failed to open log file for writing: %v", err)
		}
		host.SetLogging(fp)
	}

	go host.Serve()

	if options.ApronBind != "" {
		bind, err := parseApronBind(options.ApronBind)
		if err != nil {
			fail(9, "Invalid --apron-bind %q: %v\n", options.ApronBind, err)
		}
		var linkSecret []byte
		if len(options.ApronLink) > 0 {
			if linkSecret, err = os.ReadFile(hostKeyPath); err != nil {
				fail(3, "Failed to read identity private key: %v\n", err)
			}
		}
		links, err := remote.NewTokens(linkSecret, options.ApronLink...)
		if err != nil {
			fail(10, "Invalid --apron-link: %v\n", err)
		}
		apronConfig := apron.Config{Host: host, Auth: auth, Version: Version, RoomID: bind.roomID(), HostKey: hostKey}
		if len(links) > 0 {
			apronConfig.Links = links.Mirror
		}
		gateway := apron.New(apronConfig)
		apronListener, address, err := bind.open()
		if err != nil {
			fail(11, "Failed to listen for apron.chat on socket: %v\n", err)
		}
		printApronInvites(links, address, bind.roomID())
		// WebSockets are hijacked, which clears the timeouts.
		server := &http.Server{Handler: gateway.Handler(), ReadTimeout: 10 * time.Second, IdleTimeout: time.Minute}
		go func() {
			// The gateway takes at most 1000 WebSockets; the rest are for
			// requests on their way to it. Past that, wait rather than run
			// out of file descriptors.
			fmt.Fprintln(os.Stderr, server.Serve(netutil.LimitListener(apronListener, 1200)))
		}()
	}

	// Construct interrupt handler
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)

	<-sig // Wait for ^C signal
	fmt.Fprintln(os.Stderr, "Interrupt signal detected, shutting down.")
}

func loaderFromFile(path string, logger *golog.Logger) sshchat.KeyLoader {
	if path == "" {
		return nil
	}
	return func() ([]ssh.PublicKey, error) {
		file, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer file.Close()

		var keys []ssh.PublicKey
		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			key, _, _, _, err := ssh.ParseAuthorizedKey(scanner.Bytes())
			if err != nil {
				if err.Error() == "ssh: no key found" {
					continue // Skip line
				}
				return nil, err
			}
			keys = append(keys, key)
		}
		if keys == nil {
			logger.Warning("file", path, "contained no keys")
		}
		return keys, nil
	}
}
