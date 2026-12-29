// Package config reads the environment.
package config

import (
	"fmt"
	"os"
	"strconv"
	"time"
)

type Config struct {
	ListenAddr string
	DataDir    string
	// MinFreeBytes stay free on the disk, which is shared with everything else on the server.
	MinFreeBytes int64
	Retention    time.Duration
	// HeavySlots run video, LightSlots everything else.
	HeavySlots, LightSlots int
	// DevUser stands in for the Authentik header on a machine without a proxy. Never set it on a server.
	DevUser string
}

func Load() (Config, error) {
	c := Config{
		ListenAddr: env("CONVERT_LISTEN_ADDR", ":8080"),
		DataDir:    env("CONVERT_DATA_DIR", "data"),
		DevUser:    os.Getenv("CONVERT_DEV_USER"),
	}
	var err error
	number := func(key string, def int64) int64 {
		v, e := strconv.ParseInt(env(key, strconv.FormatInt(def, 10)), 10, 64)
		if (e != nil || v < 0) && err == nil {
			err = fmt.Errorf("%s must be a number of 0 or more", key)
		}
		return v
	}
	c.MinFreeBytes = number("CONVERT_MIN_FREE_GB", 100) * 1_000_000_000
	c.Retention = time.Duration(number("CONVERT_RETENTION_HOURS", 24)) * time.Hour
	c.HeavySlots = int(number("CONVERT_HEAVY_SLOTS", 2))
	c.LightSlots = int(number("CONVERT_LIGHT_SLOTS", 3))
	if err == nil && (c.HeavySlots == 0 || c.LightSlots == 0 || c.Retention == 0) {
		err = fmt.Errorf("slots and retention must be at least 1")
	}
	return c, err
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
