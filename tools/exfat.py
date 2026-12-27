import struct,sys
path=sys.argv[1]; mb=int(sys.argv[2])
SS=512; spc=64; sectors=mb*2048
fatoff=128
clusters=(sectors-fatoff)//spc
fatlen=((clusters+2)*4+SS-1)//SS
fatlen=(fatlen+63)//64*64
heap=fatoff+fatlen
clusters=(sectors-heap)//spc
bs=bytearray(512)
bs[0:3]=b'\xEB\x76\x90'; bs[3:11]=b'EXFAT   '
struct.pack_into('<QQIIIIIIHHBBBBB',bs,64,0,sectors,fatoff,fatlen,heap,clusters,3,0x12345678,0x0100,0,9,6,1,0x80,0xFF)
bs[510:512]=b'\x55\xAA'
secs=[bytes(bs)]
ext=bytearray(512); ext[508:512]=b'\x00\x00\x55\xAA'
secs+= [bytes(ext)]*8 + [bytes(512)]*2
region=b''.join(secs)
c=0
for i,x in enumerate(region):
    if i in (106,107,112): continue
    c=((c<<31)|(c>>1))&0xffffffff
    c=(c+x)&0xffffffff
region+=struct.pack('<I',c)*128
with open(path,'wb') as f:
    f.truncate(sectors*SS)
    f.seek(0); f.write(region); f.write(region)
    fat=struct.pack('<IIII',0xFFFFFFF8,0xFFFFFFFF,0xFFFFFFFF,0xFFFFFFFF)
    f.seek(fatoff*SS); f.write(fat)
    bm=bytearray((clusters+7)//8); bm[0]=0b11
    f.seek(heap*SS); f.write(bm)
    root=bytearray(64)
    root[0]=0x81; struct.pack_into('<IQ',root,20,2,len(bm))
    f.seek((heap+spc)*SS); f.write(root)
print(clusters,'clusters')
