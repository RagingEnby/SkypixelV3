//go:build !errorinbox

package main

import "github.com/RagingEnby/SkypixelV3/internal/logging"

// hostErrorInbox returns the error inbox hook. The deploy host keeps its own
// file that defines this function under the errorinbox build tag and builds
// with -tags errorinbox. Everywhere else there is no hook, as when Python
// could not import skypixel.error_inbox_client.
func hostErrorInbox() logging.ErrorInbox { return nil }
