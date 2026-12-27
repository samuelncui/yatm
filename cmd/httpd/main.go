package main

import (
	"errors"
	"flag"
	"log"
	"os"
	"time"

	rotatelogs "github.com/lestrrat-go/file-rotatelogs"
	"github.com/rifflock/lfshook"
	"github.com/samuelncui/yatm/internal/buildinfo"
	"github.com/samuelncui/yatm/internal/config"
	"github.com/samuelncui/yatm/internal/server"
	"github.com/samuelncui/yatm/internal/tools"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
)

var (
	configOpt = flag.String("config", "./config.yaml", "config file path")
)

func main() {
	// Offline identity checks must not create logs, load configuration or open databases.
	if buildinfo.IsVersion(os.Args[1:]) {
		if err := buildinfo.Write(os.Stdout, "yatm-httpd"); err != nil {
			log.Fatal(err)
		}
		return
	}

	// Initialize process logging before opening application resources.
	logWriter, err := rotatelogs.New(
		"./run.log.%Y%m%d%H%M",
		rotatelogs.WithLinkName("./run.log"),
		rotatelogs.WithMaxAge(time.Duration(86400)*time.Second),
		rotatelogs.WithRotationTime(time.Duration(604800)*time.Second),
	)
	if err != nil {
		panic(err)
	}
	logrus.AddHook(lfshook.NewHook(
		lfshook.WriterMap{
			logrus.PanicLevel: logWriter,
			logrus.FatalLevel: logWriter,
			logrus.ErrorLevel: logWriter,
			logrus.WarnLevel:  logWriter,
			logrus.InfoLevel:  logWriter,
		},
		&logrus.TextFormatter{},
	))

	flag.Parse()
	tools.CancelOnShutdownSignal()
	conf := config.GetConfig(*configOpt)
	if conf.Paths.Source != "" || conf.Paths.Target != "" {
		panic(usertext.Describe(usertext.With(errors.New("legacy source/target configuration requires yatm-migrate config-apply"), "The file config.yaml has paths.source or paths.target from an old version. Convert it with yatm-migrate.")))
	}

	server.Run(conf, server.Options{})
}
