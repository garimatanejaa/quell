package app;

public class PartnerController {
    @GetMapping("/partners/{partnerId}/pending")
    public Response getPartnerPendingRequests(@PathVariable Long partnerId) {
        log.info("[PartnerController] [getPartnerPendingRequests] Request | partnerId={}", partnerId);
        Response r = service.pending(partnerId);
        log.info("[PartnerController] [getPartnerPendingRequests] Response | partnerId={} | response={}", partnerId, r);
        return r;
    }

    public void summary(long hubId, long skillId, int rows) {
        String unrelated = "BOOKING_SLOT_SUMMARY_BATCH_COMPLETE";
        log.info("BOOKING_SLOT_SUMMARY_BATCH_COMPLETE hubId={}, "
                + "skillId={}, durationCount={}, "
                + "summaryRowCount={}",
                hubId, skillId, 3, rows);
    }
}
