// Guest-only acceptance fixture for the Alpine kwva driver.
#include <dlfcn.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <va/va.h>
#include <va/va_backend.h>

#define VA(call) do { VAStatus st = (call); if (st) { fprintf(stderr, "%s: %d\n", #call, st); return 1; } } while (0)
static uint8_t nal[7000] = {0x65};
static int pos = 8;
static void bits(unsigned v, unsigned n) {
    while (n--) {
        nal[pos / 8] |= ((v >> n) & 1) << (7 - pos % 8);
        pos++;
    }
}
static void ue(unsigned v) {
    unsigned n=0;
    for (unsigned x=v+1; x; x>>=1) n++;
    bits(0,n-1); bits(v+1,n);
}

int main(void) {
    void *lib = dlopen("/usr/lib/dri/kw_drv_video.so", RTLD_NOW);
    if (!lib) { fprintf(stderr, "%s\n", dlerror()); return 1; }
    VAStatus (*init)(VADriverContextP) = dlsym(lib, "__vaDriverInit_1_22");
    if (!init) return 1;
    struct VADriverVTable vt = {0};
    struct VADriverContext c = {.vtable=&vt};
    VA(init(&c));
    VAConfigID cfg;
    VAConfigAttrib attr = {VAConfigAttribRTFormat, VA_RT_FORMAT_YUV420};
    VA(vt.vaCreateConfig(&c, VAProfileH264ConstrainedBaseline, VAEntrypointVLD, &attr, 1, &cfg));
    VASurfaceID surf;
    VA(vt.vaCreateSurfaces2(&c, VA_RT_FORMAT_YUV420, 64, 64, &surf, 1, NULL, 0));
    VAContextID ctx;
    VA(vt.vaCreateContext(&c, cfg, 64, 64, VA_PROGRESSIVE, &surf, 1, &ctx));
    ue(0); ue(2); ue(0); bits(0,4); ue(0); bits(0,2); ue(0);
    for (int mb=0; mb<16; mb++) {
        ue(25);
        while (pos%8) bits(0,1);
        for (int i=0; i<256; i++) bits(32+mb*8,8);
        for (int i=0; i<64; i++) bits(90,8);
        for (int i=0; i<64; i++) bits(155,8);
    }
    bits(1,1);
    unsigned n=(pos+7)/8;
    VAPictureParameterBufferH264 pic={0};
    pic.CurrPic.picture_id=surf;
    for (int i=0;i<16;i++) {pic.ReferenceFrames[i].picture_id=VA_INVALID_SURFACE;pic.ReferenceFrames[i].flags=VA_PICTURE_H264_INVALID;}
    pic.picture_width_in_mbs_minus1=pic.picture_height_in_mbs_minus1=3;
    pic.num_ref_frames=1;
    pic.seq_fields.bits.chroma_format_idc=1;
    pic.seq_fields.bits.frame_mbs_only_flag=1;
    pic.seq_fields.bits.direct_8x8_inference_flag=1;
    pic.seq_fields.bits.pic_order_cnt_type=2;
    pic.pic_fields.bits.reference_pic_flag=1;
    VASliceParameterBufferH264 sl={.slice_data_size=n,.slice_type=2};
    VABufferID bufs[3];
    VA(vt.vaCreateBuffer(&c,ctx,VAPictureParameterBufferType,sizeof pic,1,&pic,&bufs[0]));
    VA(vt.vaCreateBuffer(&c,ctx,VASliceParameterBufferType,sizeof sl,1,&sl,&bufs[1]));
    VA(vt.vaCreateBuffer(&c,ctx,VASliceDataBufferType,n,1,nal,&bufs[2]));
    VA(vt.vaBeginPicture(&c,ctx,surf)); VA(vt.vaRenderPicture(&c,ctx,bufs,3)); VA(vt.vaEndPicture(&c,ctx));
    VA(vt.vaSyncSurface(&c,surf));
    VAImage img; VA(vt.vaDeriveImage(&c,surf,&img));
    void *raw; VA(vt.vaMapBuffer(&c,img.buf,&raw));
    uint8_t *pixels=raw;
    for (int y=0;y<64;y++) for(int x=0;x<64;x++)
        if(pixels[img.offsets[0]+y*img.pitches[0]+x]!=32+(y/16*4+x/16)*8) return 2;
    for(int y=0;y<32;y++) for(int x=0;x<64;x++)
        if(pixels[img.offsets[1]+y*img.pitches[1]+x]!=(x%2?155:90)) return 3;
    VA(vt.vaUnmapBuffer(&c,img.buf)); VA(vt.vaDestroyImage(&c,img.image_id));
    VA(vt.vaDestroyContext(&c,ctx)); VA(vt.vaDestroySurfaces(&c,&surf,1)); VA(vt.vaDestroyConfig(&c,cfg)); VA(vt.vaTerminate(&c));
    puts("NV12 64x64 all 6144 samples verified");
    return 0;
}
