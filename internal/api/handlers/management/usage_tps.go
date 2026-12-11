package management

import (
	"net/http"
	"time"
	_ "time/tzdata"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/redisqueue"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagehistory"
)

// GetUsageTPS reports recent generation speed or a seven-day breakdown in the requested time zone.
func (h *Handler) GetUsageTPS(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	now := time.Now()
	if zone := c.Query("time_zone"); zone != "" {
		location, err := time.LoadLocation(zone)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid time_zone"})
			return
		}
		days, errDays := usagehistory.DailyTPS(c.Request.Context(), now.In(location))
		if errDays != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "usage history unavailable"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"days": days})
		return
	}
	point, models, err := usagehistory.LiveByModel(now)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "usage history unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"models": models, "live": point, "recording_enabled": redisqueue.Enabled() && redisqueue.UsageStatisticsEnabled(),
	})
}
