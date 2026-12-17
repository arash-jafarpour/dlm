package config

import (
	"fmt"
	"net/url"
)

func (c *Config) Validate() error {
	if err := ValidateNumChunks(c.NumChunks); err != nil {
		return err
	}
	if err := ValidateQueueJobs(c.QueueJobs); err != nil {
		return err
	}
	if err := ValidateMaxRetries(c.MaxRetries); err != nil {
		return err
	}
	if err := ValidateQueueFile(c.QueueFile); err != nil {
		return err
	}
	if err := ValidateCompletedFile(c.CompletedFile); err != nil {
		return err
	}
	if err := ValidateOutputDir(c.OutputDir); err != nil {
		return err
	}
	if err := ValidateProxy(c.Proxy); err != nil {
		return err
	}
	if c.DialTimeout < 0 {
		return fmt.Errorf("dial_timeout cannot be negative")
	}
	return nil
}

// Validation functions for individual fields
func ValidateNumChunks(chunks int) error {
	if chunks < 1 {
		return fmt.Errorf("num_chunks must be at least 1")
	}
	if chunks > 16 {
		return fmt.Errorf("num_chunks cannot exceed 16")
	}
	return nil
}

// ValidateQueueJobs bounds parallel queue downloads defensively: 1 keeps
// the sequential behavior, and sane upper bounds keep the terminal output
// (one active file per job) readable and the server polite.
func ValidateQueueJobs(jobs int) error {
	if jobs < 1 {
		return fmt.Errorf("queue_jobs must be at least 1")
	}
	if jobs > 8 {
		return fmt.Errorf("queue_jobs cannot exceed 8")
	}
	return nil
}

func ValidateMaxRetries(retries int) error {
	if retries < 0 {
		return fmt.Errorf("max_retries cannot be negative")
	}
	if retries > 10 {
		return fmt.Errorf("max_retries cannot exceed 10")
	}
	return nil
}

func ValidateQueueFile(path string) error {
	if path == "" {
		return fmt.Errorf("queue_file cannot be empty")
	}
	return nil
}

func ValidateCompletedFile(path string) error {
	if path == "" {
		return fmt.Errorf("completed_file cannot be empty")
	}
	return nil
}

func ValidateOutputDir(path string) error {
	if path == "" {
		return fmt.Errorf("output_dir cannot be empty")
	}
	return nil
}

// ValidateProxy accepts an empty value (direct connection or environment
// proxy) or an http, https, socks5, or socks5h proxy URL.
func ValidateProxy(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("proxy must be a valid URL: %w", err)
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return fmt.Errorf("proxy scheme must be http, https, socks5, or socks5h")
	}
	if u.Host == "" {
		return fmt.Errorf("proxy must include host:port")
	}
	return nil
}

func ValidateInsecureSkipVerify(value string) error {
	if value != "true" && value != "false" {
		return fmt.Errorf("insecure_skip_verify must be 'true' or 'false'")
	}
	return nil
}
