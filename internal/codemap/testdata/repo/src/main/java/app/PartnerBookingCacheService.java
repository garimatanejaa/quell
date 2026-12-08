package app;

public class PartnerBookingCacheService {
    public void evict(List<Long> ids) {
        log.info("[PartnerBookingCacheService] Evicting cache for {} partners", ids.size());
        for (Long id : ids) {
            cache.remove(id);
            log.info("[PartnerBookingCacheService] Evicted cache for partnerId: {}", id);
        }
        String label = "Evicted cache for partnerId";
    }

    public void admin(String type, boolean has) {
        log.info("Admin getAdminBookings called: searchType={}, hasSearch={}",
                type, has);
    }
}
