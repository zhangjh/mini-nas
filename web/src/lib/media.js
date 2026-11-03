// 媒体类型判定集中在这里：列表、网格、去重面板、预览都走同一套扩展名，
// 避免各处各写一份正则后行为不一致。
//
// 视频缩略图同样由服务端 ffmpeg 抽帧（GET /api/thumb）：手机拍的 4K 素材
// 普遍是 HEVC Main10，浏览器 <video> 连首帧都解不出来。
// 与服务端 imgcodec 的可解码格式保持一致：HEIC/HEIF 目前没有可用解码器，
// 算进来只会让前端请求到 404 后留下裂图。
export const IMAGE_EXT = /\.(jpe?g|png|gif|webp|bmp)$/i
export const VIDEO_EXT = /\.(mp4|m4v|mkv|avi|mov|webm|wmv|flv|ts|m2ts|mts|3gp|mpg|mpeg)$/i
export const AUDIO_EXT = /\.(mp3|wav|flac|ogg|aac|m4a)$/i

// mediaKind 返回 'image' | 'video' | 'audio' | 'file'。
export function mediaKind(nameOrPath) {
  if (!nameOrPath) return 'file'
  if (IMAGE_EXT.test(nameOrPath)) return 'image'
  if (VIDEO_EXT.test(nameOrPath)) return 'video'
  if (AUDIO_EXT.test(nameOrPath)) return 'audio'
  return 'file'
}

// hasPoster 判断是否有服务端缩略图：图片直接缩，视频抽帧。
export function hasPoster(nameOrPath) {
  const kind = mediaKind(nameOrPath)
  return kind === 'image' || kind === 'video'
}
