package config

import "os"

func getenv(key string) string { return os.Getenv(key) }

func readFile(name string) ([]byte, error) { return os.ReadFile(name) }
