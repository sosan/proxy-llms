package controllers

import (
	"proxy-llms-go/internal/rtk"
	"proxy-llms-go/internal/types"
)

// Thin adapters over the RTK package, used by applyPayloadMiddlewares.
func rtkCompress(payload types.Payload, enabled bool) rtk.CompressionStats {
	return rtk.CompressMessages(payload, enabled)
}

func rtkFormatLog(stats rtk.CompressionStats) string {
	return rtk.FormatRtkLog(stats)
}

func rtkInjectCaveman(payload types.Payload, format, level string) {
	rtk.InjectCaveman(payload, format, level)
}
