package handlers

import (
	"net/url"
	"strings"

	"github.com/gofiber/fiber/v2"
	"gonote/internal/services"
)

func resolvePathParam(c *fiber.Ctx, notesDir string) (string, bool) {
	// TrimPrefix 与 resolvePathParamTrimmed 保持一致：Fiber 通配参数带前导 "/"，
	// 去掉后两条解析路径的语义才相同（否则 ValidatePathSecurity 内 Join 会产生
	// "//path" 形式的中间值，Windows 分隔符行为也不一致）。
	path := strings.TrimPrefix(c.Params("*"), "/")
	decoded, err := url.PathUnescape(path)
	if err != nil {
		c.Status(400).JSON(fiber.Map{"detail": "Invalid path encoding"})
		return "", false
	}
	if !services.ValidatePathSecurity(notesDir, decoded) {
		c.Status(400).JSON(fiber.Map{"detail": "Invalid path"})
		return "", false
	}
	return decoded, true
}

func resolvePathParamTrimmed(c *fiber.Ctx, notesDir string) (string, error) {
	path := strings.TrimPrefix(c.Params("*"), "/")
	decoded, err := url.PathUnescape(path)
	if err != nil {
		return "", fiber.NewError(fiber.StatusBadRequest, "Invalid path encoding")
	}
	if !services.ValidatePathSecurity(notesDir, decoded) {
		return "", fiber.NewError(fiber.StatusBadRequest, "Invalid path")
	}
	return decoded, nil
}

func validatePath(c *fiber.Ctx, notesDir, path string) bool {
	if !services.ValidatePathSecurity(notesDir, path) {
		c.Status(400).JSON(fiber.Map{"detail": "Invalid path"})
		return false
	}
	return true
}