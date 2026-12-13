// fake_metalold.h: the legacy command buffer stand-ins of tests/fake_metalold.m, which tests/test_shim.py builds as a
// dylib named MetalOld.dylib (beside the fake wrapper, named Metal) so that their image is MetalOld's, as on the image.
#import <Foundation/Foundation.h>

// MetalOld's command buffer: waitUntilScheduled / waitUntilCompleted return once the scheduled (completed) handlers
// have run; -schedule and -complete play the driver's completion path
@interface Fake_MTLCommandBuffer : NSObject
@property uint64_t signalled;
- (void)encodeSignalEvent:(id)event value:(uint64_t)value;
- (void)waitUntilScheduled;
- (void)waitUntilCompleted;
- (void)schedule;
- (void)complete;
@end

// a MetalOld command buffer class whose async waits another image implements (tests/fake_external.m)
@interface Ext_MTLCommandBuffer : NSObject @end
